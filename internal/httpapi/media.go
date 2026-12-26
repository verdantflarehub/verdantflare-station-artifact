package httpapi

import (
	"bytes"
	"encoding/json"
	"io"
	"mime"
	"net/http"

	"github.com/verdantflarehub/verdantflare-station-artifact/internal/artifact"
	"github.com/verdantflarehub/verdantflare-station-artifact/internal/strictjson"
)

type mediaScope artifact.MediaScope

func delegatedScope(r *http.Request) bool {
	return len(r.Header.Values("X-Project-Id")) > 0 || len(r.Header.Values("X-World-Draft-Id")) > 0
}

func (m mediaScope) authorized(r *http.Request) bool {
	if !artifact.MediaScope(m).Valid() {
		return false
	}
	if m.WorldDraftID != "" {
		return len(r.Header.Values("X-Project-Id")) == 0 && oneHeader(r, "X-World-Draft-Id") == m.WorldDraftID
	}
	return len(r.Header.Values("X-World-Draft-Id")) == 0 && oneHeader(r, "X-Project-Id") == m.ProjectID
}

func (s *Server) budgetMediaRef(w http.ResponseWriter, r *http.Request) {
	var req struct {
		mediaScope
		ArtifactID string `json:"artifact_id"`
	}
	if !decode(w, r, &req) {
		return
	}
	if !req.authorized(r) {
		failure(w, r, artifact.ErrForbidden)
		return
	}
	ref, err := s.service.QuoteMediaRef(r.Context(), principal(r), artifact.MediaScope(req.mediaScope), req.ArtifactID)
	result(w, r, map[string]artifact.ContentRef{"content_ref": ref}, err)
}

// Only trusted adapters may exchange the public ID for the internal ContentRef.
// Access to the project must be established by the caller before delegation.
func (s *Server) resolveMedia(w http.ResponseWriter, r *http.Request) {
	var req struct {
		mediaScope
		ArtifactID string `json:"artifact_id"`
	}
	if !decode(w, r, &req) {
		return
	}
	if !req.authorized(r) {
		failure(w, r, artifact.ErrForbidden)
		return
	}
	v, err := s.service.ResolveScopedMedia(r.Context(), principal(r), artifact.MediaScope(req.mediaScope), req.ArtifactID)
	result(w, r, v, err)
}

// Desktop uses the same validated arguments and reservation as the MCP
// route. Blob access still goes through the desktop upload registry.
func (s *Server) mediaOperation(w http.ResponseWriter, r *http.Request) {
	mt, _, err := mime.ParseMediaType(oneHeader(r, "Content-Type"))
	if err != nil || mt != "application/json" {
		failure(w, r, artifact.ErrInvalid)
		return
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, (16<<10)+1))
	if err != nil || len(data) > 16<<10 {
		failure(w, r, artifact.ErrInvalid)
		return
	}
	op := "lookup"
	if r.URL.Path == "/v2/artifacts/media/prepare" {
		op = "prepare_media"
	}
	v, err := s.mediaCall(r, op, data)
	result(w, r, v, err)
}

func (s *Server) mediaCall(r *http.Request, op string, args []byte) (any, error) {
	ctx, p := r.Context(), principal(r)
	decode := func(dst any) error {
		if strictjson.Decode(bytes.NewReader(args), maxJSON, dst) != nil {
			return artifact.ErrInvalid
		}
		return nil
	}
	switch op {
	case "read":
		var in struct {
			mediaScope
			Mode                 string `json:"mode"`
			ArtifactID           string `json:"artifact_id"`
			RevisionID           string `json:"revision_id,omitempty"`
			WorldDraftRevisionID string `json:"world_draft_revision_id,omitempty"`
		}
		if err := decode(&in); err != nil {
			return nil, err
		}
		if !in.authorized(r) {
			return nil, artifact.ErrForbidden
		}
		access := artifact.Access{ProjectID: in.ProjectID, RevisionID: in.RevisionID, WorldDraftID: in.WorldDraftID, WorldDraftRevisionID: in.WorldDraftRevisionID}
		if !access.Valid() || (in.Mode != "metadata" && in.Mode != "download") {
			return nil, artifact.ErrInvalid
		}
		v, err := s.service.ResolveScopedMedia(ctx, p, artifact.MediaScope(in.mediaScope), in.ArtifactID)
		if err != nil {
			return nil, err
		}
		result := artifact.MediaHit(v)
		if in.Mode == "download" {

			result.ContentPath = downloadContentPath(v.ContentRef, access)
		}
		return result, nil
	case "lookup":
		var fields map[string]json.RawMessage
		if json.Unmarshal(args, &fields) != nil {
			return nil, artifact.ErrInvalid
		}
		if _, ok := fields["artifact_id"]; ok {
			var in struct {
				mediaScope
				ArtifactID string `json:"artifact_id"`
			}
			if err := decode(&in); err != nil {
				return nil, err
			}
			if !in.authorized(r) {
				return nil, artifact.ErrForbidden
			}
			v, err := s.service.ResolveScopedMedia(ctx, p, artifact.MediaScope(in.mediaScope), in.ArtifactID)
			if err != nil {
				return nil, err
			}
			return artifact.MediaHit(v), nil
		}
		var in struct {
			mediaScope
			SHA256 string `json:"sha256"`
			Size   int64  `json:"size"`
		}
		if err := decode(&in); err != nil {
			return nil, err
		}
		if !in.authorized(r) {
			return nil, artifact.ErrForbidden
		}
		return s.service.LookupScopedMedia(ctx, p, artifact.MediaScope(in.mediaScope), in.SHA256, in.Size)
	case "prepare_media":
		var in struct {
			mediaScope
			Mode    string `json:"mode"`
			WriteID string `json:"write_id"`
			SHA256  string `json:"sha256"`
			Size    int64  `json:"size"`
			MIME    string `json:"mime"`
		}
		if err := decode(&in); err != nil {
			return nil, err
		}
		if !in.authorized(r) {
			return nil, artifact.ErrForbidden
		}
		if in.Mode != op {
			return nil, artifact.ErrInvalid
		}
		return s.service.PrepareMedia(ctx, p, artifact.PrepareRequest{WriteID: in.WriteID, SHA256: in.SHA256, Size: in.Size, MIME: in.MIME, Source: artifact.Source{Kind: "user_import", ProjectID: in.ProjectID, WorldDraftID: in.WorldDraftID}})
	case "commit_media":
		var in struct {
			mediaScope
			Mode     string `json:"mode"`
			UploadID string `json:"upload_id"`
		}
		if err := decode(&in); err != nil {
			return nil, err
		}
		if !in.authorized(r) {
			return nil, artifact.ErrForbidden
		}
		if in.Mode != op {
			return nil, artifact.ErrInvalid
		}
		return s.service.CommitScopedMedia(ctx, p, artifact.MediaScope(in.mediaScope), in.UploadID)
	}
	return nil, artifact.ErrInvalid
}

// projectMediaContent is for authorized backend consumers before a project
// revision exists. It cannot resolve a caller-provided legacy ContentRef.
func (s *Server) projectMediaContent(w http.ResponseWriter, r *http.Request) {
	if !empty(w, r) {
		return
	}
	scope := mediaScope{ProjectID: oneHeader(r, "X-Project-Id")}
	if r.Method != "GET" || r.URL.RawQuery != "" || r.URL.ForceQuery || len(r.Header.Values("X-Studio-Client")) != 0 || !scope.authorized(r) {
		failure(w, r, artifact.ErrForbidden)
		return
	}
	v, err := s.service.ResolveMedia(r.Context(), principal(r), scope.ProjectID, r.PathValue("mediaID"))
	if err != nil {
		failure(w, r, err)
		return
	}
	s.streamContent(w, r, v.ContentRef, artifact.Access{})
}
