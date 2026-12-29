package artifact

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"sort"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/verdantflarehub/verdantflare-station-artifact/internal/storage"
	"github.com/verdantflarehub/verdantflare-station-artifact/migrations"
)

type Service struct {
	db      *pgxpool.Pool
	blobs   storage.Backend
	storeID string
	maxSize int64
}

func New(ctx context.Context, db *pgxpool.Pool, blobs storage.Backend, storeID string, maxSize int64) (*Service, error) {
	if db == nil || blobs == nil || !ValidID(storeID) || maxSize <= 0 || maxSize > 1<<50 {
		return nil, ErrInvalid
	}
	if err := migrations.Check(ctx, db, storeID); err != nil {
		return nil, err
	}
	return &Service{db: db, blobs: blobs, storeID: storeID, maxSize: maxSize}, nil
}

func (s *Service) Ready(ctx context.Context) error { return migrations.Check(ctx, s.db, s.storeID) }
func rollback(tx pgx.Tx)                           { _ = tx.Rollback(context.Background()) }
func lockKey(ctx context.Context, tx pgx.Tx, key string) error {
	_, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1,0))", key)
	return err
}
func audit(ctx context.Context, tx pgx.Tx, p Principal, action, resource string) error {
	id, err := newID()
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, "INSERT INTO station.artifact_events(event_id,organization_id,subject_id,action,resource_id,request_id) VALUES($1,$2,$3,$4,$5,$6)", id, p.OrganizationID, p.SubjectID, action, resource, p.RequestID)
	return err
}

const uploadColumns = `upload_id::text,version_id::text,artifact_id::text,state,object_id::text,organization_id::text,created_by::text,version_no,source,sha256,size,mime,request_sha256`

func scanUpload(row pgx.Row) (Upload, error) {
	var u Upload
	var source []byte
	err := row.Scan(&u.UploadID, &u.VersionID, &u.ArtifactID, &u.State, &u.ObjectID, &u.OrganizationID, &u.CreatedBy, &u.VersionNo, &source, &u.SHA256, &u.Size, &u.MIME, &u.RequestHash)
	if errors.Is(err, pgx.ErrNoRows) {
		return u, ErrNotFound
	}
	if err != nil {
		return u, err
	}
	if err = json.Unmarshal(source, &u.Source); err != nil {
		return u, err
	}
	u.ContentPath = "/v2/artifacts/uploads/" + u.UploadID + "/content"
	return u, nil
}

func (s *Service) Prepare(ctx context.Context, p Principal, r PrepareRequest) (Upload, error) {
	return s.prepare(ctx, p, r, "", r)
}

// PrepareImport separates checked imports from ordinary uploads using the same write ID.
func (s *Service) PrepareImport(ctx context.Context, p Principal, r PrepareRequest) (Upload, error) {
	if r.Source.Kind != "user_import" || !ValidID(r.Source.ProjectID) || r.ArtifactID != "" {
		return Upload{}, ErrInvalid
	}
	return s.prepare(ctx, p, r, "", struct {
		Import PrepareRequest `json:"import"`
	}{r})
}

func (s *Service) prepare(ctx context.Context, p Principal, r PrepareRequest, output string, request any) (Upload, error) {
	if !p.Valid() {
		return Upload{}, ErrForbidden
	}
	if clientDraftDenied(ctx, r.Source, r.MIME) {
		return Upload{}, ErrForbidden
	}
	if !r.Valid(s.maxSize) {
		return Upload{}, ErrInvalid
	}
	digest, err := fingerprint(request)
	if err != nil {
		return Upload{}, err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return Upload{}, err
	}
	defer rollback(tx)
	var u Upload
	// An explicit target requests a new revision, not a new original.
	if r.ArtifactID == "" && scopedMediaImport(r.Source, r.MIME) {
		u, err = s.prepareLegacyMedia(ctx, tx, p, r, digest)
	} else {
		u, err = s.prepareTx(ctx, tx, p, r, output, digest)
	}
	if err != nil {
		return Upload{}, err
	}
	return u, tx.Commit(ctx)
}

func lockWrite(ctx context.Context, tx pgx.Tx, p Principal, id string) error {
	return lockKey(ctx, tx, "upload:"+p.OrganizationID+":"+p.SubjectID+":"+id)
}

func (s *Service) prepareTx(ctx context.Context, tx pgx.Tx, p Principal, r PrepareRequest, output, digest string) (Upload, error) {
	var err error
	if err = lockWrite(ctx, tx, p, r.WriteID); err != nil {
		return Upload{}, err
	}
	// A pending or hit-only media request also owns its write key.
	var conflict bool
	if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM station.artifact_media_requests
 WHERE organization_id=$1 AND created_by=$2 AND write_id=$3 AND request_sha256<>$4)`, p.OrganizationID, p.SubjectID, r.WriteID, digest).Scan(&conflict); err != nil {
		return Upload{}, err
	}
	if conflict {
		return Upload{}, ErrConflict
	}
	u, err := scanUpload(tx.QueryRow(ctx, "SELECT "+uploadColumns+" FROM station.artifact_uploads WHERE organization_id=$1 AND created_by=$2 AND write_id=$3", p.OrganizationID, p.SubjectID, r.WriteID))
	if err == nil {
		if u.RequestHash != digest {
			return Upload{}, ErrConflict
		}
		return u, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return Upload{}, err
	}
	if output != "" {
		prior, e := originalUpload(ctx, tx, p, r, output)
		if e == nil {
			return prior, nil
		}
		if !errors.Is(e, ErrNotFound) {
			return Upload{}, e
		}
	}
	artifactID := r.ArtifactID
	if artifactID == "" {
		artifactID, err = newID()
		if err != nil {
			return Upload{}, err
		}
		if _, err = tx.Exec(ctx, "INSERT INTO station.artifact_artifacts(artifact_id,organization_id,created_by) VALUES($1,$2,$3)", artifactID, p.OrganizationID, p.SubjectID); err != nil {
			return Upload{}, err
		}
	} else {
		var original []byte
		err = tx.QueryRow(ctx, "SELECT source FROM station.artifact_uploads WHERE organization_id=$1 AND artifact_id=$2 ORDER BY version_no LIMIT 1", p.OrganizationID, artifactID).Scan(&original)
		if errors.Is(err, pgx.ErrNoRows) {
			return Upload{}, ErrNotFound
		}
		if err != nil {
			return Upload{}, err
		}
		var source Source
		if err = json.Unmarshal(original, &source); err != nil {
			return Upload{}, err
		}
		if !source.SameOrigin(r.Source) {
			return Upload{}, ErrForbidden
		}
	}
	ids := make([]string, 3)
	for i := range ids {
		ids[i], err = newID()
		if err != nil {
			return Upload{}, err
		}
	}
	var versionNo int64
	err = tx.QueryRow(ctx, "UPDATE station.artifact_artifacts SET next_version_no=next_version_no+1 WHERE organization_id=$1 AND artifact_id=$2 RETURNING next_version_no-1", p.OrganizationID, artifactID).Scan(&versionNo)
	if err != nil {
		return Upload{}, err
	}
	source, err := json.Marshal(r.Source)
	if err != nil {
		return Upload{}, err
	}
	u, err = scanUpload(tx.QueryRow(ctx, `INSERT INTO station.artifact_uploads(upload_id,organization_id,created_by,write_id,request_sha256,artifact_id,version_id,version_no,object_id,source,sha256,size,mime)
VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13) RETURNING `+uploadColumns, ids[0], p.OrganizationID, p.SubjectID, r.WriteID, digest, artifactID, ids[1], versionNo, ids[2], source, r.SHA256, r.Size, r.MIME))
	if err != nil {
		return Upload{}, err
	}
	if output != "" {
		_, err = tx.Exec(ctx, `INSERT INTO station.artifact_generation_originals(organization_id,service_id,order_id,output_id,version_id) VALUES($1,$2,$3,$4,$5)`, p.OrganizationID, r.Source.ServiceID, r.Source.RunID, output, u.VersionID)
		if err != nil {
			return Upload{}, err
		}
	}
	if err = audit(ctx, tx, p, "upload.prepare", u.UploadID); err != nil {
		return Upload{}, err
	}
	return u, nil
}

func (s *Service) Upload(ctx context.Context, p Principal, id string) (Upload, error) {
	if !p.Valid() || !ValidID(id) {
		return Upload{}, ErrInvalid
	}
	u, err := scanUpload(s.db.QueryRow(ctx, "SELECT "+uploadColumns+" FROM station.artifact_uploads WHERE organization_id=$1 AND created_by=$2 AND upload_id=$3", p.OrganizationID, p.SubjectID, id))
	if err == nil && clientDraftDenied(ctx, u.Source, u.MIME) {
		return Upload{}, ErrForbidden
	}
	return u, err
}

func (s *Service) Put(ctx context.Context, p Principal, id string, r io.Reader) (Upload, error) {
	u, err := s.Upload(ctx, p, id)
	if err != nil {
		return Upload{}, err
	}
	// The advisory lock spans the backend existence check and immutable put so
	// two Artifact replicas cannot race to overwrite the same object key.
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return Upload{}, err
	}
	defer rollback(tx)
	if err = lockKey(ctx, tx, "object:"+u.ObjectID); err != nil {
		return Upload{}, err
	}
	if err = checkClaim(ctx, tx, u); err != nil {
		return Upload{}, err
	}
	// Upload rows outlive deletion. Re-read after taking the same object
	// lock as Delete, even if the first read observed a prepared upload.
	if err = tx.QueryRow(ctx, "SELECT state FROM station.artifact_uploads WHERE upload_id=$1", id).Scan(&u.State); err != nil {
		return Upload{}, err
	}
	obj := storage.Object{ID: u.ObjectID, SHA256: u.SHA256, Size: u.Size}
	if u.State == "committed" {
		if _, err = s.version(ctx, tx, p.OrganizationID, u.VersionID); err != nil {
			return Upload{}, err
		}
		// A retry may verify an existing object, but must never recreate it.
		if err = s.blobs.Verify(ctx, obj); errors.Is(err, os.ErrNotExist) || errors.Is(err, storage.ErrCorrupt) {
			return Upload{}, ErrNotReady
		}
		if err != nil {
			return Upload{}, err
		}
		if r == nil {
			return Upload{}, ErrInvalid
		}
		h := sha256.New()
		n, err := io.Copy(h, io.LimitReader(r, u.Size+1))
		if err != nil {
			return Upload{}, err
		}
		if n != u.Size || hex.EncodeToString(h.Sum(nil)) != u.SHA256 {
			return Upload{}, ErrInvalid
		}
		return u, tx.Commit(ctx)
	}
	var header imageHeader
	if r != nil && dimensionCandidate(u) {
		r = io.TeeReader(r, &header)
	}
	_, err = s.blobs.Put(ctx, obj, r)
	if errors.Is(err, storage.ErrMismatch) || errors.Is(err, storage.ErrInvalid) {
		return Upload{}, ErrInvalid
	}
	if errors.Is(err, storage.ErrConflict) {
		return Upload{}, ErrConflict
	}
	if err != nil {
		return Upload{}, err
	}
	if len(header) > 0 {
		if err = header.stage(ctx, tx, u); err != nil {
			return Upload{}, err
		}
	}
	return u, tx.Commit(ctx)
}

func (s *Service) Commit(ctx context.Context, p Principal, id string) (Version, error) {
	u, err := s.Upload(ctx, p, id)
	if err != nil {
		return Version{}, err
	}
	err = s.blobs.Verify(ctx, storage.Object{ID: u.ObjectID, SHA256: u.SHA256, Size: u.Size})
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, storage.ErrCorrupt) {
		return Version{}, ErrNotReady
	}
	if err != nil {
		return Version{}, err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return Version{}, err
	}
	defer rollback(tx)
	// A concurrent PUT may have finished writing bytes but still be staging the header.
	if dimensionCandidate(u) {
		if err = lockKey(ctx, tx, "object:"+u.ObjectID); err != nil {
			return Version{}, err
		}
	}
	u, err = scanUpload(tx.QueryRow(ctx, "SELECT "+uploadColumns+" FROM station.artifact_uploads WHERE organization_id=$1 AND created_by=$2 AND upload_id=$3 FOR UPDATE", p.OrganizationID, p.SubjectID, id))
	if err != nil {
		return Version{}, err
	}
	if u.State == "committed" {
		v, err := s.version(ctx, tx, p.OrganizationID, u.VersionID)
		if err != nil {
			return Version{}, err
		}
		return v, tx.Commit(ctx)
	}
	if scopeOf(u.Source).Valid() && media(u.MIME) && u.Size > 0 {
		k := mediaKey{p.OrganizationID, p.SubjectID, scopeOf(u.Source), u.SHA256, u.Size}
		if err = k.lock(ctx, tx); err != nil {
			return Version{}, err
		}
	}
	if err = checkClaim(ctx, tx, u); err != nil {
		return Version{}, err
	}
	if u.Source.Kind == "legacy_import" {
		original := u.Source.Original
		key := struct {
			Org, Service, Artifact, Version string
		}{p.OrganizationID, original.ServiceID, original.ArtifactID, original.VersionID}
		hash, _ := fingerprint(key)
		if err = lockKey(ctx, tx, "legacy:"+hash); err != nil {
			return Version{}, err
		}
		var prior string
		err = tx.QueryRow(ctx, "SELECT version_id::text FROM station.artifact_legacy_refs WHERE organization_id=$1 AND service_id=$2 AND legacy_artifact_id=$3 AND legacy_version_id=$4", p.OrganizationID, original.ServiceID, original.ArtifactID, original.VersionID).Scan(&prior)
		if err == nil {
			return Version{}, ErrConflict
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return Version{}, err
		}
	}
	_, err = tx.Exec(ctx, "INSERT INTO station.artifact_objects(object_id,organization_id,storage_key,sha256,size) VALUES($1,$2,$3,$4,$5)", u.ObjectID, p.OrganizationID, "objects/"+u.ObjectID, u.SHA256, u.Size)
	if err != nil {
		return Version{}, err
	}
	if dimensionCandidate(u) {
		_, err = tx.Exec(ctx, `UPDATE station.artifact_image_dimensions SET object_id=$1
        WHERE upload_id=$2 AND organization_id=$3 AND sha256=$4 AND object_id IS NULL`,
			u.ObjectID, u.UploadID, u.OrganizationID, u.SHA256)
		if err != nil {
			return Version{}, err
		}
	}
	source, _ := json.Marshal(u.Source)
	_, err = tx.Exec(ctx, `INSERT INTO station.artifact_versions(version_id,artifact_id,organization_id,version_no,object_id,source,sha256,size,mime,created_by)
VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, u.VersionID, u.ArtifactID, p.OrganizationID, u.VersionNo, u.ObjectID, source, u.SHA256, u.Size, u.MIME, p.SubjectID)
	if err != nil {
		return Version{}, err
	}
	if u.Source.Kind == "legacy_import" {
		o := u.Source.Original
		_, err = tx.Exec(ctx, "INSERT INTO station.artifact_legacy_refs(organization_id,service_id,legacy_artifact_id,legacy_version_id,version_id) VALUES($1,$2,$3,$4,$5)", p.OrganizationID, o.ServiceID, o.ArtifactID, o.VersionID, u.VersionID)
		if err != nil {
			return Version{}, err
		}
	}
	if _, err = tx.Exec(ctx, "UPDATE station.artifact_uploads SET state='committed',committed_at=now() WHERE upload_id=$1", u.UploadID); err != nil {
		return Version{}, err
	}
	if err = s.recordMedia(ctx, tx, p, u); err != nil {
		return Version{}, err
	}
	if err = audit(ctx, tx, p, "upload.commit", u.VersionID); err != nil {
		return Version{}, err
	}
	v, err := s.version(ctx, tx, p.OrganizationID, u.VersionID)
	if err != nil {
		return Version{}, err
	}
	return v, tx.Commit(ctx)
}

type querier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

// ResolveLegacy reuses an existing immutable mapping within the caller's organization.
func (s *Service) ResolveLegacy(ctx context.Context, p Principal, source Source) (Version, error) {
	if !p.Valid() {
		return Version{}, ErrForbidden
	}
	if source.Kind != "legacy_import" || !source.Valid() {
		return Version{}, ErrInvalid
	}
	o := source.Original
	var id string
	err := s.db.QueryRow(ctx, "SELECT version_id::text FROM station.artifact_legacy_refs WHERE organization_id=$1 AND service_id=$2 AND legacy_artifact_id=$3 AND legacy_version_id=$4", p.OrganizationID, o.ServiceID, o.ArtifactID, o.VersionID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return Version{}, ErrNotFound
	}
	if err != nil {
		return Version{}, err
	}
	v, err := s.version(ctx, s.db, p.OrganizationID, id)
	if err != nil {
		return Version{}, err
	}
	return s.Get(ctx, p, v.ContentRef, Access{})
}

func (s *Service) version(ctx context.Context, q querier, org, id string) (Version, error) {
	var v Version
	var source []byte
	err := q.QueryRow(ctx, `SELECT version_id::text,artifact_id::text,organization_id::text,version_no,object_id::text,source,sha256,size,mime,created_by::text,created_at
FROM station.artifact_versions WHERE organization_id=$1 AND version_id=$2`, org, id).Scan(&v.VersionID, &v.ArtifactID, &v.OrganizationID, &v.VersionNo, &v.ObjectID, &source, &v.SHA256, &v.Size, &v.MIME, &v.CreatedBy, &v.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return v, ErrNotFound
	}
	if err != nil {
		return v, err
	}
	if err = json.Unmarshal(source, &v.Source); err != nil {
		return v, err
	}
	v.StoreID = s.storeID
	v.SchemaVersion = 2
	v.CreatedAt = v.CreatedAt.UTC()
	return v, nil
}

func (s *Service) resolve(ctx context.Context, p Principal, ref ContentRef, access Access) (Version, error) {
	if !p.Valid() || !ref.Valid() || !access.Valid() {
		return Version{}, ErrInvalid
	}
	if ref.StoreID != s.storeID {
		return Version{}, ErrNotFound
	}
	v, err := s.version(ctx, s.db, p.OrganizationID, ref.VersionID)
	if err != nil {
		return Version{}, err
	}
	// Studio validates project revision membership separately on publication.
	if draft, client := ctx.Value(studioDraftKey{}).(string); client && v.Source.WorldDraftID != "" && media(v.MIME) && access.ProjectID == "" {
		// A fixed-ID lookup already carries a verified draft header. Ordinary
		// reads instead carry a revision checked by the gateway.
		if (draft != v.Source.WorldDraftID && access.WorldDraftID != v.Source.WorldDraftID) || v.CreatedBy != p.SubjectID {
			return Version{}, ErrForbidden
		}
	}
	if ref.ArtifactID != v.ArtifactID {
		return Version{}, ErrNotFound
	}
	return v, nil
}

func (s *Service) Get(ctx context.Context, p Principal, ref ContentRef, access Access) (Version, error) {
	v, err := s.resolve(ctx, p, ref, access)
	if err != nil {
		return v, err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return Version{}, err
	}
	defer rollback(tx)
	if err = audit(ctx, tx, p, "version.read", v.VersionID); err != nil {
		return Version{}, err
	}
	return v, tx.Commit(ctx)
}

func (s *Service) Open(ctx context.Context, p Principal, ref ContentRef, access Access) (Version, storage.Reader, error) {
	v, err := s.Get(ctx, p, ref, access)
	if err != nil {
		return Version{}, nil, err
	}
	f, err := s.blobs.Open(ctx, storage.Object{ID: v.ObjectID, SHA256: v.SHA256, Size: v.Size})
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, storage.ErrCorrupt) {
		return Version{}, nil, ErrNotReady
	}
	return v, f, err
}

func canonicalRefs(refs []ContentRef) ([]ContentRef, error) {
	if len(refs) == 0 || len(refs) > 10001 {
		return nil, ErrInvalid
	}
	refs = append([]ContentRef{}, refs...)
	sort.Slice(refs, func(i, j int) bool { return refs[i].VersionID < refs[j].VersionID })
	for i, r := range refs {
		if !r.Valid() || (i > 0 && r.VersionID == refs[i-1].VersionID) {
			return nil, ErrInvalid
		}
	}
	return refs, nil
}

// Retain performs a stateless content-readiness check for compatibility with
// upper-layer clients without recording retention locks or reverse callbacks.
func (s *Service) Retain(ctx context.Context, p Principal, r RetainRequest) (Retention, error) {
	if !p.Valid() {
		return Retention{}, ErrForbidden
	}
	if !r.Owner.Valid() {
		return Retention{}, ErrInvalid
	}
	refs, err := canonicalRefs(r.Refs)
	if err != nil {
		return Retention{}, err
	}
	for _, ref := range refs {
		if ref.StoreID != s.storeID {
			return Retention{}, ErrNotFound
		}
		v, err := s.version(ctx, s.db, p.OrganizationID, ref.VersionID)
		if err != nil {
			return Retention{}, err
		}
		if ref.ArtifactID != v.ArtifactID {
			return Retention{}, ErrNotFound
		}
		err = s.blobs.Verify(ctx, storage.Object{ID: v.ObjectID, SHA256: v.SHA256, Size: v.Size})
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, storage.ErrCorrupt) {
			return Retention{}, ErrNotReady
		}
		if err != nil {
			return Retention{}, err
		}
	}
	return Retention{Owner: r.Owner, Refs: refs, Released: false}, nil
}

func (s *Service) Retention(_ context.Context, p Principal, o Owner) (Retention, error) {
	if !p.Valid() {
		return Retention{}, ErrForbidden
	}
	if !o.Valid() {
		return Retention{}, ErrInvalid
	}
	return Retention{Owner: o, Refs: []ContentRef{}, Released: false}, nil
}

func (s *Service) Release(_ context.Context, p Principal, o Owner) error {
	if !p.Valid() {
		return ErrForbidden
	}
	if !o.Valid() {
		return ErrInvalid
	}
	return nil
}

// Delete directly removes the physical S3/local object and its database mapping rows.
func (s *Service) Delete(ctx context.Context, p Principal, ref ContentRef, reason string) error {
	if reason != "" && !validText(reason) {
		return ErrInvalid
	}
	v, err := s.resolve(ctx, p, ref, Access{})
	if err != nil {
		return err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer rollback(tx)
	if err = lockKey(ctx, tx, "object:"+v.ObjectID); err != nil {
		return err
	}
	var objectID string
	var protected bool
	err = tx.QueryRow(ctx, `SELECT v.object_id::text, EXISTS (
 SELECT 1 FROM station.artifact_generation_originals o WHERE o.version_id=v.version_id
 ) FROM station.artifact_versions v WHERE v.organization_id=$1 AND v.artifact_id=$2 AND v.version_id=$3 FOR UPDATE OF v`, p.OrganizationID, ref.ArtifactID, v.VersionID).Scan(&objectID, &protected)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if protected {
		return ErrRetained
	}
	if _, err = tx.Exec(ctx, "DELETE FROM station.artifact_legacy_refs WHERE organization_id=$1 AND version_id=$2", p.OrganizationID, v.VersionID); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, "DELETE FROM station.artifact_versions WHERE organization_id=$1 AND version_id=$2", p.OrganizationID, v.VersionID); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, "DELETE FROM station.artifact_objects WHERE organization_id=$1 AND object_id=$2", p.OrganizationID, objectID); err != nil {
		return err
	}
	if err = audit(ctx, tx, p, "version.delete", v.VersionID); err != nil {
		return err
	}
	if err = s.blobs.Delete(ctx, objectID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
