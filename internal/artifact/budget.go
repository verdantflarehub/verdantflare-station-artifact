package artifact

import "context"

// QuoteVersion never opens a blob or inserts a version.read audit record.
func (s *Service) QuoteVersion(ctx context.Context, p Principal, ref ContentRef, access Access, deleting bool) (int64, string, error) {
	v, err := s.resolve(ctx, p, ref, access)
	if err != nil {
		return 0, "", err
	}
	if deleting {
		var protected bool
		if err = s.db.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM station.artifact_generation_originals WHERE version_id=$1)", v.VersionID).Scan(&protected); err != nil {
			return 0, "", err
		}
		if protected {
			return 0, "", ErrRetained
		}
	}
	return v.Size, v.MIME, nil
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

func (s *Service) QuoteUpload(ctx context.Context, p Principal, scope MediaScope, id string) (int64, error) {
	u, err := s.Upload(ctx, p, id)
	if err != nil {
		return 0, err
	}
	if scope != (MediaScope{}) {
		if !scope.Valid() || !scopedMediaImport(u.Source, u.MIME) || scopeOf(u.Source) != scope {
			return 0, ErrForbidden
		}
		ok, err := registeredImport(ctx, s.db, u.VersionID, false)
		if err != nil {
			return 0, err
		}
		if !ok {
			return 0, ErrForbidden
		}
	} else if u.Source.Kind != "user_edit" && u.Source.Kind != "user_import" {
		return 0, ErrForbidden
	}
	return u.Size, nil
}
func (s *Service) CheckQuoteWrite(ctx context.Context, r PrepareRequest, scoped, text bool) error {
	if clientDraftDenied(ctx, r.Source, r.MIME) {
		return ErrForbidden
	}
	if (r.WriteID != "" && !ValidID(r.WriteID)) || !r.validPayload(s.maxSize, text) || scoped && (!media(r.MIME) || r.Size <= 0 || r.Source.Kind != "user_import" || r.ArtifactID != "") {
		return ErrInvalid
	}
	return nil
}
func (s *Service) ValidQuoteLookup(sha string, size int64) bool {
	return hashPattern.MatchString(sha) && size > 0 && size <= s.maxSize
}
