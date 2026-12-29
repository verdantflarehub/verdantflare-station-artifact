package httpapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"time"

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
		v["message"] = "Remove the unsupported parameter and retry."
	}
	b, _ := json.Marshal(v)
	mcprpc.Result(w, r, map[string]any{"content": []map[string]string{{"type": "text", "text": string(b)}}, "structuredContent": v, "isError": true})
}

// Only fixed project media checks are available to business clients.
// This endpoint never dispatches an MCP call or opens the original.
func (s *Server) mediaBudget(w http.ResponseWriter, r *http.Request) {
	s.readMediaBudget(w, r, false)
}

func (s *Server) readMediaBudget(w http.ResponseWriter, r *http.Request, scoped bool) {
	var in struct {
		Tool      string         `json:"tool"`
		Arguments map[string]any `json:"arguments"`
	}
	if !decode(w, r, &in) {
		return
	}
	project := oneHeader(r, "X-Project-Id")
	a := in.Arguments
	if scoped {
		access, _ := a["access"].(map[string]any)
		rev, _ := access["project_revision_id"].(string)
		if in.Tool != "artifact.read" || len(access) != 2 || !artifact.ValidID(rev) || len(r.Header.Values("Content-Encoding")) != 0 {
			failure(w, r, artifact.ErrForbidden)
			return
		}
	}
	if !artifact.ValidID(project) || len(r.Header.Values("X-World-Draft-Id")) != 0 {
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
	ctx, p := r.Context(), principal(r)
	if !p.Valid() {
		failure(w, r, artifact.ErrForbidden)
		return
	}
	var size int64
	var dimensions artifact.ImageDimensions
	var mime string
	var err error
	switch in.Tool {
	case "artifact.lookup":
		size, mime, err = s.service.QuoteMedia(ctx, p, artifact.MediaScope{ProjectID: project}, a["artifact_id"].(string))
	case "artifact.read":
		var read struct {
			Mode   string              `json:"mode"`
			Ref    artifact.ContentRef `json:"content_ref"`
			Access artifact.Access     `json:"access"`
		}
		raw, e := json.Marshal(a)
		if e != nil || strictjson.Decode(bytes.NewReader(raw), maxJSON, &read) != nil || !read.Ref.Valid() || !read.Access.Valid() || read.Access.ProjectID != project {
			failure(w, r, artifact.ErrInvalid)
			return
		}
		if scoped {
			size, dimensions, err = s.service.QuotePhotoCraftRead(ctx, p, read.Ref, read.Access)
		} else {
			size, _, err = s.service.QuoteScopedRead(ctx, p, read.Ref, read.Access)
		}
	}
	if err != nil {
		failure(w, r, err)
		return
	}
	basis := map[string]any{"count": 1, "operation": strings.TrimPrefix(in.Tool, "artifact."), "size_bytes": size}
	if scoped && dimensions.Width > 0 && dimensions.Height > 0 {
		basis["width"], basis["height"] = dimensions.Width, dimensions.Height
	}
	if mime != "" {
		basis["mime"] = mime
	}
	if in.Tool == "artifact.read" {
		basis["mode"] = "metadata"
	}
	output(w, http.StatusOK, map[string]any{"tool": in.Tool, "estimated_at": time.Now().UTC().Format(time.RFC3339Nano), "basis": basis, "status": "free", "items": []any{}, "reason": nil, "points": nil})
}
