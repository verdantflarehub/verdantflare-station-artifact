package httpapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/verdantflarehub/verdantflare-station-artifact/internal/artifact"
	"github.com/verdantflarehub/verdantflare-station-artifact/internal/mcprpc"
	"github.com/verdantflarehub/verdantflare-station-artifact/internal/strictjson"
)

func controlField(a map[string]any) string {
	for k := range a {
		switch strings.ToLower(strings.ReplaceAll(k, "_", "")) {
		case "budget", "budgetlimit", "budgetunit", "budgetpercall", "totalbudget", "priceceiling", "costlimit", "maxcost", "maxprice", "points", "platformpoints", "quoteid",
			"approval", "approved", "approvalid", "budgetapproved":
			return k
		}
	}
	return ""
}
func budgetError(w http.ResponseWriter, r mcprpc.Request, code, field string) {
	v := map[string]string{"code": code, "field": field}
	if code == "unsupported_parameter" {
		v["message"] = "Update the client and use artifact.budget before execution."
	}
	b, _ := json.Marshal(v)
	mcprpc.Result(w, r, map[string]any{"content": []map[string]string{{"type": "text", "text": string(b)}}, "structuredContent": v, "isError": true})
}
func (s *Server) quote(r *http.Request, name string, a map[string]any) (any, error) {
	return s.quoteOperation(r, name, a, false)
}
func (s *Server) quoteOperation(r *http.Request, name string, a map[string]any, scopedRead bool) (any, error) {
	ctx, p := r.Context(), principal(r)
	if !p.Valid() {
		return nil, artifact.ErrForbidden
	}
	raw, err := json.Marshal(a)
	if err != nil {
		return nil, artifact.ErrInvalid
	}
	decode := func(v any) bool { return strictjson.Decode(bytes.NewReader(raw), maxJSON, v) == nil }
	var size int64
	var mediaMIME string
	mode, _ := a["mode"].(string)
	switch name {
	case "artifact.lookup", "artifact.read":
		if _, hasID := a["artifact_id"]; hasID || name == "artifact.lookup" {
			var in struct {
				mediaScope
				Mode          string `json:"mode,omitempty"`
				ID            string `json:"artifact_id,omitempty"`
				Revision      string `json:"revision_id,omitempty"`
				DraftRevision string `json:"world_draft_revision_id,omitempty"`
				SHA           string `json:"sha256,omitempty"`
				Size          int64  `json:"size,omitempty"`
			}
			if !decode(&in) {
				return nil, artifact.ErrInvalid
			}
			if !in.authorized(r) {
				return nil, artifact.ErrForbidden
			}
			if name == "artifact.read" {
				access := artifact.Access{ProjectID: in.ProjectID, RevisionID: in.Revision, WorldDraftID: in.WorldDraftID, WorldDraftRevisionID: in.DraftRevision}
				if len(a) != 4 || !access.Valid() || (mode != "metadata" && mode != "download") {
					return nil, artifact.ErrInvalid
				}
			} else if hasID && len(a) != 2 || !hasID && (len(a) != 3 || !s.service.ValidQuoteLookup(in.SHA, in.Size)) {
				return nil, artifact.ErrInvalid
			}
			if hasID {
				size, mediaMIME, err = s.service.QuoteMedia(ctx, p, artifact.MediaScope(in.mediaScope), in.ID)
			} else {
				size = in.Size
			}
		} else {
			var in struct {
				Mode   string              `json:"mode"`
				Ref    artifact.ContentRef `json:"content_ref"`
				Access artifact.Access     `json:"access"`
			}
			if !decode(&in) || !in.Ref.Valid() || in.Access == (artifact.Access{}) || !in.Access.Valid() || (mode != "metadata" && mode != "text" && mode != "download") {
				return nil, artifact.ErrInvalid
			}
			if in.Access.ProjectID != "" && oneHeader(r, "X-Project-Id") != in.Access.ProjectID {
				return nil, artifact.ErrForbidden
			}
			var mime string
			if scopedRead {
				size, mime, err = s.service.QuoteScopedRead(ctx, p, in.Ref, in.Access)
			} else {
				size, mime, err = s.service.QuoteVersion(ctx, p, in.Ref, in.Access, false)
			}
			if err == nil && mode == "text" && (size > maxMCPText || !textMIME(mime)) {
				return nil, artifact.ErrInvalid
			}
		}
	case "artifact.delete":
		var in struct {
			Ref    artifact.ContentRef `json:"content_ref"`
			Reason string              `json:"reason"`
		}
		if !decode(&in) || !in.Ref.Valid() || strings.TrimSpace(in.Reason) == "" || utf8.RuneCountInString(in.Reason) > 256 {
			return nil, artifact.ErrInvalid
		}
		size, _, err = s.service.QuoteVersion(ctx, p, in.Ref, artifact.Access{}, true)
	case "artifact.import":
		var in mediaImport
		if !decode(&in) || !artifact.ValidID(in.ProjectID) {
			return nil, artifact.ErrInvalid
		}
		if in.ProjectID != oneHeader(r, "X-Project-Id") {
			return nil, artifact.ErrForbidden
		}
		if in.Ref != nil {
			if len(a) != 3 || !in.Ref.Valid() || !artifact.ValidID(in.RevisionID) {
				return nil, artifact.ErrInvalid
			}
			size, in.MIME, err = s.service.QuoteVersion(ctx, p, *in.Ref, artifact.Access{ProjectID: in.ProjectID, RevisionID: in.RevisionID}, false)
		} else {
			if _, found := a["revision_id"]; found {
				return nil, artifact.ErrInvalid
			}
			if !importOrigin(in.URL) {
				return nil, artifact.ErrForbidden
			}
			size = in.Size
			err = s.service.CheckQuoteWrite(ctx, artifact.PrepareRequest{WriteID: in.WriteID, Source: artifact.Source{Kind: "user_import", ProjectID: in.ProjectID}, Size: size, MIME: in.MIME, SHA256: in.SHA256}, false, false)
		}
		if err == nil && (!supportedMedia(in.MIME) || size <= 0 || size > 1<<30) {
			return nil, artifact.ErrInvalid
		}
	case "artifact.write":
		switch mode {
		case "commit", "status", "commit_media":
			var in struct {
				mediaScope
				Mode   string `json:"mode"`
				Upload string `json:"upload_id"`
			}
			if !decode(&in) || !artifact.ValidID(in.Upload) {
				return nil, artifact.ErrInvalid
			}
			if mode == "commit_media" {
				if len(a) != 3 || !in.authorized(r) {
					return nil, artifact.ErrForbidden
				}
			} else if len(a) != 2 {
				return nil, artifact.ErrInvalid
			}
			size, err = s.service.QuoteUpload(ctx, p, artifact.MediaScope(in.mediaScope), in.Upload)
		case "text", "prepare", "prepare_media":
			var in struct {
				mediaScope
				WriteID    string           `json:"write_id,omitempty"`
				ArtifactID string           `json:"artifact_id,omitempty"`
				Source     *artifact.Source `json:"source,omitempty"`
				SHA256     string           `json:"sha256,omitempty"`
				Size       *int64           `json:"size,omitempty"`
				MIME       string           `json:"mime"`
				Mode       string           `json:"mode"`
				Text       *string          `json:"text,omitempty"`
			}
			if !decode(&in) {
				return nil, artifact.ErrInvalid
			}
			if mode == "prepare_media" {
				if len(a) != 5 && !(len(a) == 6 && in.WriteID != "") {
					return nil, artifact.ErrInvalid
				}
				if !in.authorized(r) {
					return nil, artifact.ErrForbidden
				}
				for _, key := range []string{"text", "artifact_id", "source"} {
					if _, ok := a[key]; ok {
						return nil, artifact.ErrInvalid
					}
				}
				in.Source = &artifact.Source{Kind: "user_import", ProjectID: in.ProjectID, WorldDraftID: in.WorldDraftID}
			} else {
				if in.Source == nil || !userSource(*in.Source) || in.ProjectID != "" || in.WorldDraftID != "" {
					return nil, artifact.ErrInvalid
				}
				if !(mediaScope{ProjectID: in.Source.ProjectID, WorldDraftID: in.Source.WorldDraftID}).authorized(r) {
					return nil, artifact.ErrForbidden
				}
			}
			if mode == "text" {
				_, ok := a["text"].(string)
				if !ok || !textMIME(in.MIME) || len(*in.Text) > maxMCPText || a["sha256"] != nil || a["size"] != nil {
					return nil, artifact.ErrInvalid
				}
				size = int64(len(*in.Text))
			} else if in.Text != nil || in.Size == nil {
				return nil, artifact.ErrInvalid
			} else {
				size = *in.Size
			}
			err = s.service.CheckQuoteWrite(ctx, artifact.PrepareRequest{WriteID: in.WriteID, ArtifactID: in.ArtifactID, Source: *in.Source, SHA256: in.SHA256, Size: size, MIME: in.MIME}, mode == "prepare_media", mode == "text")
		default:
			return nil, artifact.ErrInvalid
		}
	default:
		return nil, artifact.ErrInvalid
	}
	if err != nil {
		return nil, err
	}
	basis := map[string]any{"count": 1, "size_bytes": size, "operation": strings.TrimPrefix(name, "artifact.")}
	if mediaMIME != "" && name == "artifact.lookup" {
		basis["mime"] = mediaMIME
	}
	if mode != "" {
		basis["mode"] = mode
	}
	return map[string]any{"tool": name, "estimated_at": time.Now().UTC().Format(time.RFC3339Nano), "basis": basis, "status": "free", "items": []any{}, "reason": nil, "points": nil}, nil
}

// Only fixed project media checks are available to business clients.
// This endpoint never dispatches an MCP call or opens the original.
func (s *Server) mediaBudget(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Tool      string         `json:"tool"`
		Arguments map[string]any `json:"arguments"`
	}
	if !decode(w, r, &in) {
		return
	}
	project := oneHeader(r, "X-Project-Id")
	a := in.Arguments
	if !artifact.ValidID(project) || oneHeader(r, "X-World-Draft-Id") != "" {
		failure(w, r, artifact.ErrForbidden)
		return
	}
	switch in.Tool {
	case "artifact.lookup":
		id, _ := a["artifact_id"].(string)
		if digest, exists := a["personal_audio_sha256"]; exists {
			sha, ok := digest.(string)
			if len(a) != 3 || id == "" || a["project_id"] != project || !ok || len(sha) != 64 || strings.Trim(sha, "0123456789abcdef") != "" {
				failure(w, r, artifact.ErrInvalid)
				return
			}
			size, err := s.service.QuotePersonalAudio(r.Context(), principal(r), project, id, sha)
			if err != nil {
				failure(w, r, err)
				return
			}
			basis := map[string]any{"operation": "lookup", "mode": "personal_audio", "count": 1, "size_bytes": size, "mime": "audio/wav"}
			output(w, http.StatusOK, map[string]any{"tool": in.Tool, "estimated_at": time.Now().UTC().Format(time.RFC3339Nano), "basis": basis, "status": "free", "items": []any{}, "reason": nil, "points": nil})
			return
		}
		if len(a) != 2 || id == "" || a["project_id"] != project {
			failure(w, r, artifact.ErrInvalid)
			return
		}
	case "artifact.read":
		access, _ := a["access"].(map[string]any)
		if len(a) != 3 || a["content_ref"] == nil || a["mode"] != "metadata" || access["project_id"] != project {
			failure(w, r, artifact.ErrInvalid)
			return
		}
	default:
		failure(w, r, artifact.ErrInvalid)
		return
	}
	q, err := s.quoteOperation(r, in.Tool, a, true)
	if err != nil {
		failure(w, r, err)
		return
	}
	output(w, http.StatusOK, q)
}
