package artifact

import (
	"context"
	"errors"
	"mime"
	"os"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/verdantflarehub/verdantflare-station-artifact/internal/storage"
)

// MediaID names the version, never the mutable logical asset or a provider ID.
func (v Version) MediaID() string { return "vfa1_" + v.VersionID }

func media(mime string) bool {
	typ, _, ok := strings.Cut(strings.ToLower(mime), "/")
	return ok && (typ == "image" || typ == "video" || typ == "audio" || typ == "model")
}

// Only the general media protocol records both a matching request and claim.
// Ordinary imports may be consent-bound. Their original ContentRef remains
// available through the separately authorized legacy path.
const generalImport = `SELECT 1 FROM station.artifact_uploads u
 JOIN station.artifact_media_requests m USING(organization_id,created_by,write_id,request_sha256)
 JOIN station.artifact_media_claims c ON c.upload_id=u.upload_id`

func registeredImport(ctx context.Context, q querier, version string, committed bool) (bool, error) {
	var registered bool
	err := q.QueryRow(ctx, "SELECT EXISTS("+generalImport+`
 WHERE u.version_id=$1 AND (c.state='committed' OR (NOT $2::boolean AND c.state='active')))`, version, committed).Scan(&registered)
	return registered, err
}

func checkMediaAccess(ctx context.Context, q querier, v Version, project string) error {
	if v.Source.ProjectID != project || !media(v.MIME) {
		return ErrNotFound
	}
	if v.Source.Kind == "user_import" {
		ok, err := registeredImport(ctx, q, v.VersionID, true)
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
	}
	return nil
}

// CommitMedia refuses legacy or restricted upload handles before committing.
func (s *Service) CommitMedia(ctx context.Context, p Principal, project, id string) (MediaResult, error) {
	if !ValidID(project) {
		return MediaResult{}, ErrInvalid
	}
	u, err := s.Upload(ctx, p, id)
	if err != nil {
		return MediaResult{}, err
	}
	if !projectImport(u.Source, u.MIME) || u.Source.ProjectID != project {
		return MediaResult{}, ErrForbidden
	}
	ok, err := registeredImport(ctx, s.db, u.VersionID, false)
	if err != nil {
		return MediaResult{}, err
	}
	if !ok {
		return MediaResult{}, ErrForbidden
	}
	v, err := s.Commit(ctx, p, id)
	if err != nil {
		return MediaResult{}, err
	}
	return MediaHit(v), nil
}

// Project access is granted upstream. Never use a guessed ID to discover
// files in a different project, even within the caller's organization.
func (s *Service) ResolveMedia(ctx context.Context, p Principal, project, id string) (Version, error) {
	version, ok := strings.CutPrefix(id, "vfa1_")
	if !p.Valid() || !ValidID(project) || !ok || !ValidID(version) {
		return Version{}, ErrInvalid
	}
	v, err := s.version(ctx, s.db, p.OrganizationID, version)
	if err != nil {
		return Version{}, err
	}
	if err = checkMediaAccess(ctx, s.db, v, project); err != nil {
		return Version{}, err
	}
	return s.Get(ctx, p, v.ContentRef, Access{})
}

type MediaResult struct {
	Status      string `json:"status"`
	ArtifactID  string `json:"artifact_id,omitempty"`
	SHA256      string `json:"sha256,omitempty"`
	Size        int64  `json:"size,omitempty"`
	MIME        string `json:"mime,omitempty"`
	UploadID    string `json:"upload_id,omitempty"`
	ContentPath string `json:"content_path,omitempty"`
}

func MediaHit(v Version) MediaResult {
	return MediaResult{Status: "hit", ArtifactID: v.MediaID(), SHA256: v.SHA256, Size: v.Size, MIME: v.MIME}
}

type mediaKey struct {
	org, subject, project, sha string
	size                       int64
}

func (k mediaKey) args() []any { return []any{k.org, k.subject, k.project, k.sha, k.size} }
func (k mediaKey) lock(ctx context.Context, tx pgx.Tx) error {
	// Short transaction lock serializes LRU updates and reservations, not transfers.
	return lockKey(ctx, tx, "media:"+k.org+":"+k.subject+":"+k.project)
}

const mediaWhere = "organization_id=$1 AND created_by=$2 AND project_id=$3 AND sha256=$4 AND size=$5"

func (k mediaKey) touch(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `INSERT INTO station.artifact_recent_media(organization_id,created_by,project_id,sha256,size)
 VALUES($1,$2,$3,$4,$5) ON CONFLICT (organization_id,created_by,project_id,sha256,size)
 DO UPDATE SET touched_at=clock_timestamp()`, k.args()...)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `DELETE FROM station.artifact_recent_media WHERE organization_id=$1 AND created_by=$2 AND project_id=$3
 AND (sha256,size) IN (SELECT sha256,size FROM station.artifact_recent_media
 WHERE organization_id=$1 AND created_by=$2 AND project_id=$3 ORDER BY touched_at DESC,sha256,size OFFSET 2000)`, k.org, k.subject, k.project)
	return err
}

func checkClaim(ctx context.Context, tx pgx.Tx, u Upload) error {
	if u.VersionNo > 1 || !projectImport(u.Source, u.MIME) {
		return nil
	}
	var obsolete bool
	err := tx.QueryRow(ctx, "SELECT NOT EXISTS(SELECT 1 FROM station.artifact_media_claims WHERE upload_id=$1 AND state IN ('active','committed'))", u.UploadID).Scan(&obsolete)
	if err != nil {
		return err
	}
	if obsolete {
		return ErrConflict
	}
	return nil
}

func (s *Service) recordMedia(ctx context.Context, tx pgx.Tx, p Principal, u Upload) error {
	if u.Source.ProjectID == "" || u.Size == 0 || !media(u.MIME) {
		return nil
	}
	k := mediaKey{p.OrganizationID, p.SubjectID, u.Source.ProjectID, u.SHA256, u.Size}
	if err := k.touch(ctx, tx); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, "UPDATE station.artifact_media_claims SET state='committed' WHERE upload_id=$1 AND state='active'", u.UploadID)
	return err
}

// The index is only a window. Re-check live versions on every hit so deleted
// objects are not returned and equal bytes cannot silently merge two origins.
func (s *Service) findMedia(ctx context.Context, tx pgx.Tx, p Principal, k mediaKey, recentOnly bool) (MediaResult, error) {
	if recentOnly {
		var exists bool
		if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM station.artifact_recent_media WHERE "+mediaWhere+")", k.args()...).Scan(&exists); err != nil {
			return MediaResult{}, err
		}
		if !exists {
			return MediaResult{Status: "miss"}, nil
		}
	}
	// A legacy upload may be a private photo. Only a matching media request
	// establishes that this import was registered through the general channel.
	rows, err := tx.Query(ctx, `SELECT version_id::text FROM station.artifact_versions v
 WHERE organization_id=$1 AND created_by=$2 AND source->>'project_id'=$3 AND sha256=$4 AND size=$5
 AND (source->>'kind' <> 'user_import' OR EXISTS (
 `+generalImport+`
 WHERE u.version_id=v.version_id AND c.state='committed'))
 AND lower(mime) ~ '^(image|video|audio|model)/' LIMIT 2`, k.args()...)
	if err != nil {
		return MediaResult{}, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return MediaResult{}, err
	}
	if len(ids) == 0 {
		return MediaResult{Status: "miss"}, nil
	}
	if len(ids) > 1 {
		return MediaResult{Status: "ambiguous"}, nil
	}
	v, err := s.version(ctx, tx, k.org, ids[0])
	if err != nil {
		return MediaResult{}, err
	}
	if err = audit(ctx, tx, p, "media.lookup", v.VersionID); err != nil {
		return MediaResult{}, err
	}
	if recentOnly {
		_, err = tx.Exec(ctx, "UPDATE station.artifact_recent_media SET touched_at=clock_timestamp() WHERE "+mediaWhere, k.args()...)
		return MediaHit(v), err
	}
	return MediaHit(v), k.touch(ctx, tx)
}

func (s *Service) LookupMedia(ctx context.Context, p Principal, project, sha string, size int64) (MediaResult, error) {
	if !p.Valid() || !ValidID(project) || !hashPattern.MatchString(sha) || size <= 0 || size > s.maxSize {
		return MediaResult{}, ErrInvalid
	}
	k := mediaKey{p.OrganizationID, p.SubjectID, project, sha, size}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return MediaResult{}, err
	}
	defer rollback(tx)
	if err = k.lock(ctx, tx); err != nil {
		return MediaResult{}, err
	}
	result, err := s.findMedia(ctx, tx, p, k, true)
	if err != nil {
		return MediaResult{}, err
	}
	return result, tx.Commit(ctx)
}

func (s *Service) PrepareMedia(ctx context.Context, p Principal, r PrepareRequest) (MediaResult, error) {
	if !p.Valid() || !r.Valid(s.maxSize) || r.Source.Kind != "user_import" || !ValidID(r.Source.ProjectID) || r.ArtifactID != "" || !media(r.MIME) || r.Size <= 0 {
		return MediaResult{}, ErrInvalid
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return MediaResult{}, err
	}
	defer rollback(tx)
	k := mediaKey{p.OrganizationID, p.SubjectID, r.Source.ProjectID, r.SHA256, r.Size}
	if err = k.lock(ctx, tx); err != nil {
		return MediaResult{}, err
	}
	digest, err := fingerprint(struct{ Media PrepareRequest }{r})
	if err != nil {
		return MediaResult{}, err
	}
	if err = lockWrite(ctx, tx, p, r.WriteID); err != nil {
		return MediaResult{}, err
	}
	var saved string
	var pinned *string
	err = tx.QueryRow(ctx, `INSERT INTO station.artifact_media_requests(organization_id,created_by,write_id,request_sha256)
 VALUES($1,$2,$3,$4) ON CONFLICT (organization_id,created_by,write_id) DO UPDATE SET write_id=EXCLUDED.write_id
 RETURNING request_sha256,version_id::text`, k.org, k.subject, r.WriteID, digest).Scan(&saved, &pinned)
	if err != nil {
		return MediaResult{}, err
	}
	if saved != digest {
		return MediaResult{}, ErrConflict
	}
	if pinned != nil {
		v, err := s.version(ctx, tx, k.org, *pinned)
		if err != nil {
			return MediaResult{}, err
		}
		if err = checkMediaAccess(ctx, tx, v, k.project); err != nil {
			return MediaResult{}, err
		}
		if !sameMediaType(v.MIME, r.MIME) {
			return MediaResult{}, ErrConflict
		}
		return MediaHit(v), tx.Commit(ctx)
	}
	result, err := s.prepareMediaLocked(ctx, tx, p, k, r, digest, false)
	if err != nil {
		return MediaResult{}, err
	}
	if result.Status == "hit" {
		if !sameMediaType(result.MIME, r.MIME) {
			return MediaResult{}, ErrConflict
		}
		_, err = tx.Exec(ctx, `UPDATE station.artifact_media_requests SET version_id=$4 WHERE organization_id=$1 AND created_by=$2 AND write_id=$3`, k.org, k.subject, r.WriteID, strings.TrimPrefix(result.ArtifactID, "vfa1_"))
		if err != nil {
			return MediaResult{}, err
		}
	}
	return result, tx.Commit(ctx)
}

func (s *Service) prepareMediaLocked(ctx context.Context, tx pgx.Tx, p Principal, k mediaKey, r PrepareRequest, digest string, legacy bool) (MediaResult, error) {
	// Check an earlier write before considering a newer match or taking a lease.
	old, err := scanUpload(tx.QueryRow(ctx, "SELECT "+uploadColumns+" FROM station.artifact_uploads WHERE organization_id=$1 AND created_by=$2 AND write_id=$3", k.org, k.subject, r.WriteID))
	if err == nil {
		if old.RequestHash != digest {
			return MediaResult{}, ErrConflict
		}
		if old.State == "committed" {
			v, err := s.version(ctx, tx, k.org, old.VersionID)
			if err != nil {
				return MediaResult{}, err
			}
			return MediaHit(v), nil
		}
	} else if !errors.Is(err, ErrNotFound) {
		return MediaResult{}, err
	}
	if legacy {
		// Without explicit reuse authority, refuse a second legacy transfer without
		// disclosing the first upload's identity. The original key may still replay.
		var duplicate bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM station.artifact_media_claims c
 JOIN station.artifact_uploads u USING(upload_id)
 JOIN station.artifact_versions v ON v.version_id=u.version_id
 WHERE c.organization_id=$1 AND c.created_by=$2 AND c.project_id=$3 AND c.sha256=$4 AND c.size=$5
 AND c.state='committed' AND u.write_id<>$6)`, append(k.args(), r.WriteID)...).Scan(&duplicate); err != nil {
			return MediaResult{}, err
		}
		if duplicate {
			return MediaResult{}, ErrConflict
		}
	}
	result, err := s.findMedia(ctx, tx, p, k, false)
	if err != nil || result.Status != "miss" {
		return result, err
	}
	var id string
	var expired bool
	err = tx.QueryRow(ctx, "SELECT upload_id::text,expires_at<=clock_timestamp() FROM station.artifact_media_claims WHERE "+mediaWhere+" AND state='active'", k.args()...).Scan(&id, &expired)
	if err == nil {
		if id != old.UploadID && !expired {
			return MediaResult{Status: "pending"}, nil
		}
		u, err := scanUpload(tx.QueryRow(ctx, "SELECT "+uploadColumns+" FROM station.artifact_uploads WHERE upload_id=$1", id))
		if err != nil {
			return MediaResult{}, err
		}
		if err = lockKey(ctx, tx, "object:"+u.ObjectID); err != nil {
			return MediaResult{}, err
		}
		// A lost PUT receipt must never force the client to upload again.
		err = s.blobs.Verify(ctx, storage.Object{ID: u.ObjectID, SHA256: u.SHA256, Size: u.Size})
		if err == nil {
			if id != old.UploadID {
				// A different key can recover a lost receipt only for a general media upload.
				general, err := registeredImport(ctx, tx, u.VersionID, false)
				if err != nil {
					return MediaResult{}, err
				}
				if !general || !sameMediaType(u.MIME, r.MIME) {
					return MediaResult{Status: "pending"}, nil
				}
			}
			return MediaResult{Status: "ready", UploadID: id}, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return MediaResult{}, err
		}
		if id == old.UploadID {
			_, err = tx.Exec(ctx, "UPDATE station.artifact_media_claims SET expires_at=clock_timestamp()+interval '15 minutes' WHERE upload_id=$1", id)
			return MediaResult{Status: "prepared", UploadID: id, ContentPath: u.ContentPath}, err
		}
		if old.UploadID != "" {
			return MediaResult{}, ErrConflict
		}
		if _, err = tx.Exec(ctx, "UPDATE station.artifact_media_claims SET state='superseded' WHERE upload_id=$1", id); err != nil {
			return MediaResult{}, err
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return MediaResult{}, err
	}
	if old.UploadID != "" {
		return MediaResult{}, ErrConflict
	}
	u, err := s.prepareTx(ctx, tx, p, r, "", digest)
	if err != nil {
		return MediaResult{}, err
	}
	_, err = tx.Exec(ctx, `INSERT INTO station.artifact_media_claims(organization_id,created_by,project_id,sha256,size,upload_id)
 VALUES($1,$2,$3,$4,$5,$6)`, append(k.args(), u.UploadID)...)
	return MediaResult{Status: "prepared", UploadID: u.UploadID, ContentPath: u.ContentPath}, err
}

func sameMediaType(a, b string) bool {
	ma, _, ea := mime.ParseMediaType(a)
	mb, _, eb := mime.ParseMediaType(b)
	return ea == nil && eb == nil && ma == mb
}

func projectImport(src Source, mime string) bool {
	return src.Kind == "user_import" && src.ProjectID != "" && media(mime)
}

// Legacy clients can only consume an Upload belonging to their own write.
// Never translate a hit or another writer's lease into permission to PUT.
func (s *Service) prepareLegacyMedia(ctx context.Context, tx pgx.Tx, p Principal, r PrepareRequest, digest string) (Upload, error) {
	if r.ArtifactID != "" || r.Size <= 0 {
		return Upload{}, ErrInvalid
	}
	k := mediaKey{p.OrganizationID, p.SubjectID, r.Source.ProjectID, r.SHA256, r.Size}
	if err := k.lock(ctx, tx); err != nil {
		return Upload{}, err
	}
	if err := lockWrite(ctx, tx, p, r.WriteID); err != nil {
		return Upload{}, err
	}
	var reserved bool
	if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM station.artifact_media_requests WHERE organization_id=$1 AND created_by=$2 AND write_id=$3)", k.org, k.subject, r.WriteID).Scan(&reserved); err != nil {
		return Upload{}, err
	}
	if reserved {
		return Upload{}, ErrConflict
	}
	result, err := s.prepareMediaLocked(ctx, tx, p, k, r, digest, true)
	if err != nil {
		return Upload{}, err
	}
	u, err := scanUpload(tx.QueryRow(ctx, "SELECT "+uploadColumns+" FROM station.artifact_uploads WHERE organization_id=$1 AND created_by=$2 AND write_id=$3", k.org, k.subject, r.WriteID))
	if errors.Is(err, ErrNotFound) {
		return Upload{}, ErrConflict
	}
	if err != nil {
		return Upload{}, err
	}
	if u.State != "committed" && result.UploadID != u.UploadID {
		return Upload{}, ErrConflict
	}
	return u, nil
}
