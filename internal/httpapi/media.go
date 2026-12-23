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

type mediaScope struct {
	ProjectID string `json:"project_id"`
}

func (m mediaScope) authorized(r *http.Request) bool {
	return artifact.ValidID(m.ProjectID) && m.ProjectID == oneHeader(r, "X-Project-Id")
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
	v, err := s.service.ResolveMedia(r.Context(), principal(r), req.ProjectID, req.ArtifactID)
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
			Mode       string `json:"mode"`
			ArtifactID string `json:"artifact_id"`
			RevisionID string `json:"revision_id"`
		}
		if err := decode(&in); err != nil {
			return nil, err
		}
		if !in.authorized(r) {
			return nil, artifact.ErrForbidden
		}
		if !artifact.ValidID(in.RevisionID) || (in.Mode != "metadata" && in.Mode != "download") {
			return nil, artifact.ErrInvalid
		}
		v, err := s.service.ResolveMedia(ctx, p, in.ProjectID, in.ArtifactID)
		if err != nil {
			return nil, err
		}
		result := artifact.MediaHit(v)
		if in.Mode == "download" {
			access := artifact.Access{ProjectID: in.ProjectID, RevisionID: in.RevisionID}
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
			v, err := s.service.ResolveMedia(ctx, p, in.ProjectID, in.ArtifactID)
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
		return s.service.LookupMedia(ctx, p, in.ProjectID, in.SHA256, in.Size)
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
		return s.service.PrepareMedia(ctx, p, artifact.PrepareRequest{WriteID: in.WriteID, SHA256: in.SHA256, Size: in.Size, MIME: in.MIME, Source: artifact.Source{Kind: "user_import", ProjectID: in.ProjectID}})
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
		u, err := s.service.Upload(ctx, p, in.UploadID)
		if err != nil {
			return nil, err
		}
		if u.Source.Kind != "user_import" || u.Source.ProjectID != in.ProjectID {
			return nil, artifact.ErrForbidden
		}
		v, err := s.service.Commit(ctx, p, in.UploadID)
		if err != nil {
			return nil, err
		}
		return artifact.MediaHit(v), nil
	}
	return nil, artifact.ErrInvalid
}
