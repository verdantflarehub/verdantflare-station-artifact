package artifact

import (
	"context"
	"errors"
	"github.com/jackc/pgx/v5"
	"github.com/verdantflarehub/verdantflare-station-artifact/internal/storage"
	"io"
	"os"
)

// PhotoScope is supplied by the consent authority, never by a general media
// client. One consent has one immutable owner and one deletable object.
type PhotoScope struct {
	ProjectID  string `json:"project_id"`
	ConsentID  string `json:"consent_id"`
	DeletionID string `json:"deletion_id"`
}
type PhotoRequest struct {
	PhotoScope
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
	MIME   string `json:"mime"`
}
type PhotoReceipt struct {
	Status     string `json:"status"`
	ArtifactID string `json:"artifact_id"`
	SHA256     string `json:"sha256,omitempty"`
	Size       int64  `json:"size,omitempty"`
	MIME       string `json:"mime,omitempty"`
}
type photo struct {
	PhotoReceipt
	object, version string
}

func (v photo) blob() storage.Object {
	return storage.Object{ID: v.object, Size: v.Size, SHA256: v.SHA256}
}

func (s *Service) photoTx(ctx context.Context, p Principal, a PhotoScope, fn func(pgx.Tx, *photo) error) (PhotoReceipt, error) {
	var zero PhotoReceipt
	if !p.Valid() || !ValidID(a.ProjectID) || !ValidID(a.ConsentID) || !ValidID(a.DeletionID) || a.ConsentID == a.DeletionID {
		return zero, ErrInvalid
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return zero, err
	}
	defer rollback(tx)
	if err = lockKey(ctx, tx, "tryon:"+a.ConsentID); err != nil {
		return zero, err
	}
	var v photo
	var allowed bool
	err = tx.QueryRow(ctx, `SELECT organization_id=$2 AND subject_id=$3 AND project_id=$4 AND deletion_id=$5,
 version_id::text,object_id::text,state,coalesce(sha256,''),coalesce(size,0),coalesce(mime,'')
 FROM station.artifact_tryon_photos WHERE consent_id=$1 FOR UPDATE`, a.ConsentID, p.OrganizationID, p.SubjectID, a.ProjectID, a.DeletionID).Scan(&allowed, &v.version, &v.object, &v.Status, &v.SHA256, &v.Size, &v.MIME)
	if err == nil {
		if !allowed {
			return zero, ErrForbidden
		}
		v.ArtifactID = "vfa1_" + v.version
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return zero, err
	}
	if err = fn(tx, &v); err != nil {
		return zero, err
	}
	if err = tx.Commit(ctx); err != nil {
		return zero, err
	}
	return v.PhotoReceipt, nil
}

func insertPhoto(ctx context.Context, tx pgx.Tx, p Principal, a PhotoScope, v *photo) error {
	var err error
	if v.version, err = newID(); err != nil {
		return err
	}
	if v.object, err = newID(); err != nil {
		return err
	}
	v.ArtifactID = "vfa1_" + v.version
	tag, err := tx.Exec(ctx, `INSERT INTO station.artifact_tryon_photos
 (consent_id,deletion_id,organization_id,subject_id,project_id,version_id,object_id,state,sha256,size,mime)
 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,nullif($9::text,''),nullif($10::bigint,0),nullif($11::text,'')) ON CONFLICT DO NOTHING`,
		a.ConsentID, a.DeletionID, p.OrganizationID, p.SubjectID, a.ProjectID, v.version, v.object, v.Status, v.SHA256, v.Size, v.MIME)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrConflict
	}
	return audit(ctx, tx, p, "tryon_"+v.Status, v.version)
}

func (s *Service) PreparePhoto(ctx context.Context, p Principal, r PhotoRequest) (PhotoReceipt, error) {
	if r.Size <= 0 || r.Size > 20<<20 || r.Size > s.maxSize || !hashPattern.MatchString(r.SHA256) || (r.MIME != "image/jpeg" && r.MIME != "image/png" && r.MIME != "image/webp") {
		return PhotoReceipt{}, ErrInvalid
	}
	return s.photoTx(ctx, p, r.PhotoScope, func(tx pgx.Tx, v *photo) error {
		switch v.Status {
		case "":
			v.PhotoReceipt = PhotoReceipt{Status: "prepared", SHA256: r.SHA256, MIME: r.MIME, Size: r.Size}
			return insertPhoto(ctx, tx, p, r.PhotoScope, v)
		case "prepared", "hit":
			if r.SHA256 != v.SHA256 || r.Size != v.Size || r.MIME != v.MIME {
				return ErrConflict
			}
			// A process can die after the immutable PUT and before committing the receipt.
			err := s.blobs.Verify(ctx, v.blob())
			if errors.Is(err, os.ErrNotExist) && v.Status == "prepared" {
				return nil
			}
			if err != nil {
				return ErrNotReady
			}
			return v.confirm(ctx, tx, p)
		default:
			return ErrForbidden
		}
	})
}

func (v *photo) confirm(ctx context.Context, tx pgx.Tx, p Principal) error {
	if v.Status == "hit" {
		return nil
	}
	if _, err := tx.Exec(ctx, `UPDATE station.artifact_tryon_photos SET state='hit' WHERE version_id=$1`, v.version); err != nil {
		return err
	}
	v.Status = "hit"
	return audit(ctx, tx, p, "tryon_commit", v.version)
}

func (s *Service) PutPhoto(ctx context.Context, p Principal, a PhotoScope, id, mime string, size int64, body io.Reader) (PhotoReceipt, error) {
	return s.photoTx(ctx, p, a, func(tx pgx.Tx, v *photo) error {
		if v.Status != "prepared" || v.ArtifactID != id {
			return ErrForbidden
		}
		if body == nil || mime != v.MIME || size != v.Size {
			return ErrInvalid
		}
		if _, err := s.blobs.Put(ctx, v.blob(), body); err != nil {
			if errors.Is(err, storage.ErrMismatch) || errors.Is(err, storage.ErrInvalid) {
				return ErrInvalid
			}
			return err
		}
		return v.confirm(ctx, tx, p)
	})
}

func (s *Service) OpenPhoto(ctx context.Context, p Principal, a PhotoScope, id string) (PhotoReceipt, storage.Reader, error) {
	var stream storage.Reader
	receipt, err := s.photoTx(ctx, p, a, func(tx pgx.Tx, v *photo) error {
		if v.Status != "hit" || v.ArtifactID != id {
			return ErrForbidden
		}
		var err error
		stream, err = s.blobs.Open(ctx, v.blob())
		if err != nil {
			return ErrNotReady
		}
		return audit(ctx, tx, p, "tryon_read", v.version)
	})
	if err != nil && stream != nil {
		stream.Close()
		stream = nil
	}
	return receipt, stream, err
}

// Persist denial before touching storage. Even a cancellation that arrives
// before the first reservation must prevent a delayed prepare from succeeding.
func (s *Service) RevokePhoto(ctx context.Context, p Principal, a PhotoScope) (PhotoReceipt, error) {
	receipt, err := s.photoTx(ctx, p, a, func(tx pgx.Tx, v *photo) error {
		switch v.Status {
		case "":
			v.Status = "revoked"
			return insertPhoto(ctx, tx, p, a, v)
		case "revoked", "revoking":
			return nil
		}
		if _, err := tx.Exec(ctx, `UPDATE station.artifact_tryon_photos SET state='revoking',sha256=NULL,size=NULL,mime=NULL WHERE version_id=$1`, v.version); err != nil {
			return err
		}
		v.PhotoReceipt = PhotoReceipt{Status: "revoking", ArtifactID: v.ArtifactID}
		return audit(ctx, tx, p, "tryon_revoking", v.version)
	})
	if err != nil || receipt.Status == "revoked" {
		return receipt, err
	}
	return s.photoTx(ctx, p, a, func(tx pgx.Tx, v *photo) error {
		if v.Status == "revoked" {
			return nil
		}
		if v.Status != "revoking" || v.ArtifactID != receipt.ArtifactID {
			return ErrForbidden
		}
		if err := s.blobs.Delete(ctx, v.object); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE station.artifact_tryon_photos SET state='revoked' WHERE version_id=$1`, v.version); err != nil {
			return err
		}
		v.Status = "revoked"
		return audit(ctx, tx, p, "tryon_revoked", v.version)
	})
}
