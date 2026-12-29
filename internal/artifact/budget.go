package artifact

import (
	"context"
	"strings"
)

// QuotePhotoCraftRead receives the exact ContentRef preflighted by Project.
// An original, personally imported project file may predate the media API.
// A media request or claim (including a revoked one) must retain its checks.
func (s *Service) QuotePhotoCraftRead(ctx context.Context, p Principal, ref ContentRef, access Access) (int64, ImageDimensions, error) {
	if !ValidID(access.ProjectID) || !ValidID(access.RevisionID) {
		return 0, ImageDimensions{}, ErrForbidden
	}
	v, err := s.resolve(ctx, p, ref, access)
	if err != nil {
		return 0, ImageDimensions{}, err
	}
	scope := MediaScope{ProjectID: access.ProjectID}
	if scopeOf(v.Source) != scope || !strings.HasPrefix(v.MIME, "image/") || v.Size <= 0 {
		return 0, ImageDimensions{}, ErrNotFound
	}
	if v.Source.Kind == "user_import" && v.CreatedBy == p.SubjectID {
		var ordinary bool
		err = s.db.QueryRow(ctx, `SELECT EXISTS (
   SELECT 1 FROM station.artifact_uploads u
   WHERE u.organization_id=$1 AND u.created_by=$2 AND u.version_id=$3
   AND NOT EXISTS (SELECT 1 FROM station.artifact_media_requests m
    WHERE m.organization_id=u.organization_id AND m.created_by=u.created_by
     AND (m.write_id=u.write_id OR m.version_id=u.version_id))
   AND NOT EXISTS (SELECT 1 FROM station.artifact_media_claims c WHERE c.upload_id=u.upload_id)
  )`, p.OrganizationID, p.SubjectID, v.VersionID).Scan(&ordinary)
		if err != nil {
			return 0, ImageDimensions{}, err
		}
		if ordinary {
			return s.imageDimensions(ctx, v)
		}
	}
	if err = checkMediaAccess(ctx, s.db, v, scope, p); err != nil {
		return 0, ImageDimensions{}, err
	}
	return s.imageDimensions(ctx, v)
}

// QuoteScopedRead enforces the same project binding as a delegated read
// without calling Get, which would record an actual read.
func (s *Service) QuoteScopedRead(ctx context.Context, p Principal, ref ContentRef, access Access) (int64, string, error) {
	v, err := s.resolve(ctx, p, ref, access)
	if err != nil {
		return 0, "", err
	}
	if err = checkMediaAccess(ctx, s.db, v, MediaScope{ProjectID: access.ProjectID}, p); err != nil {
		return 0, "", err
	}
	return v.Size, v.MIME, nil
}

func (s *Service) QuoteMedia(ctx context.Context, p Principal, scope MediaScope, id string) (int64, string, error) {
	v, err := s.quoteScopedVersion(ctx, p, scope, id)
	return v.Size, v.MIME, err
}

// QuoteMediaRef returns only the binding needed for revision authorization.
func (s *Service) QuoteMediaRef(ctx context.Context, p Principal, scope MediaScope, id string) (ContentRef, error) {
	v, err := s.quoteScopedVersion(ctx, p, scope, id)
	if err != nil {
		return ContentRef{}, err
	}
	return v.ContentRef, nil
}

func (s *Service) quoteScopedVersion(ctx context.Context, p Principal, scope MediaScope, id string) (Version, error) {
	v, err := s.scopedVersion(ctx, p, scope, id)
	if err != nil {
		return Version{}, err
	}
	return s.resolve(ctx, p, v.ContentRef, Access{})
}

// QuotePersonalAudio checks the private import without opening the WAV or
// recording version.read. Only the authenticated business listener uses it.
func (s *Service) QuotePersonalAudio(ctx context.Context, p Principal, project, id, digest string) (int64, error) {
	v, err := s.scopedVersion(ctx, p, MediaScope{ProjectID: project}, id)
	if err != nil {
		return 0, err
	}
	if v.CreatedBy != p.SubjectID || v.Source != (Source{Kind: "user_import", ProjectID: project}) ||
		v.SHA256 != digest || v.MIME != "audio/wav" || v.Size <= 0 || v.Size > 2<<20 {
		return 0, ErrForbidden
	}
	return v.Size, nil
}
