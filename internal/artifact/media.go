package artifact

import (
	"context"
	"errors"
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
	if v.Source.ProjectID != project || !media(v.MIME) {
		return Version{}, ErrNotFound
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

func checkClaim(ctx context.Context, tx pgx.Tx, id string) error {
	var obsolete bool
	err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM station.artifact_media_claims WHERE upload_id=$1 AND state='superseded')", id).Scan(&obsolete)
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
func (s *Service) findMedia(ctx context.Context, tx pgx.Tx, p Principal, k mediaKey) (MediaResult, error) {
	var exists bool
	if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM station.artifact_recent_media WHERE "+mediaWhere+")", k.args()...).Scan(&exists); err != nil {
		return MediaResult{}, err
	}
	if !exists {
		return MediaResult{Status: "miss"}, nil
	}
	rows, err := tx.Query(ctx, `SELECT version_id::text FROM station.artifact_versions
 WHERE organization_id=$1 AND created_by=$2 AND source->>'project_id'=$3 AND sha256=$4 AND size=$5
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
	_, err = tx.Exec(ctx, "UPDATE station.artifact_recent_media SET touched_at=clock_timestamp() WHERE "+mediaWhere, k.args()...)
	return MediaHit(v), err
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
	result, err := s.findMedia(ctx, tx, p, k)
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
		return MediaHit(v), tx.Commit(ctx)
	}
	result, err := s.prepareMediaLocked(ctx, tx, p, k, r, digest)
	if err != nil {
		return MediaResult{}, err
	}
	if result.Status == "hit" {
		_, err = tx.Exec(ctx, `UPDATE station.artifact_media_requests SET version_id=$4 WHERE organization_id=$1 AND created_by=$2 AND write_id=$3`, k.org, k.subject, r.WriteID, strings.TrimPrefix(result.ArtifactID, "vfa1_"))
		if err != nil {
			return MediaResult{}, err
		}
	}
	return result, tx.Commit(ctx)
}

func (s *Service) prepareMediaLocked(ctx context.Context, tx pgx.Tx, p Principal, k mediaKey, r PrepareRequest, digest string) (MediaResult, error) {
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
	result, err := s.findMedia(ctx, tx, p, k)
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
