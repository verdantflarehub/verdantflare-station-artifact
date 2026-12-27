package artifact

import "context"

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
