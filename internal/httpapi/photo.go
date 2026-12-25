package httpapi

import (
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/verdantflarehub/verdantflare-station-artifact/internal/artifact"
)

const photoBase = "/v2/artifacts/tryon-photos/"

// These routes are outside both generic multiplexers. Neither the primary
// service credential nor a general Studio transfer can grant photo access.
func photoRoute(method, path string) string {
	op, ok := strings.CutPrefix(path, photoBase)
	if !ok {
		return ""
	}
	if method == "POST" && (op == "prepare" || op == "revoke") {
		return "tryon"
	}
	fixed, ok := strings.CutSuffix(op, "/content")
	if !ok || !strings.HasPrefix(fixed, "vfa1_") || !artifact.ValidID(fixed[5:]) {
		return ""
	}
	switch method {
	case "PUT":
		return "studio-photo"
	case "GET":
		return "tryon"
	}
	return ""
}

func PhotoCallers(getenv func(string) string, primary string, now time.Time) ([]ScopedCaller, error) {
	var result []ScopedCaller
	for _, spec := range []struct{ name, prefix string }{{"tryon", "ARTIFACT_TRYON_"}, {"studio-photo", "ARTIFACT_STUDIO_PHOTO_"}, {"image-photo", "ARTIFACT_IMAGE_PHOTO_"}} {
		caller, err := parseCaller(getenv, primary, now, spec.name, spec.prefix)
		if err != nil {
			return nil, err
		}
		if caller != nil {

			result = append(result, *caller)
		}
	}
	return result, nil
}

func (s *Server) photo(w http.ResponseWriter, r *http.Request, p artifact.Principal) {
	if r.URL.RawPath != "" || r.URL.RawQuery != "" || r.URL.ForceQuery || len(r.Header.Values("X-World-Draft-Id")) != 0 || len(r.Header.Values("X-Studio-Client")) != 0 || !artifact.ValidID(oneHeader(r, "X-Project-Id")) {
		failure(w, r, artifact.ErrForbidden)
		return
	}
	pid := oneHeader(r, "X-Project-Id")
	op := strings.TrimPrefix(r.URL.Path, photoBase)
	var receipt artifact.PhotoReceipt
	var err error
	switch op {
	case "prepare":
		var req artifact.PhotoRequest
		if !decode(w, r, &req) {
			return
		}
		if req.ProjectID != pid {
			failure(w, r, artifact.ErrForbidden)
			return
		}
		receipt, err = s.service.PreparePhoto(r.Context(), p, req)
	case "revoke":
		var a artifact.PhotoScope
		if !decode(w, r, &a) {
			return
		}
		if a.ProjectID != pid {
			failure(w, r, artifact.ErrForbidden)
			return
		}
		receipt, err = s.service.RevokePhoto(r.Context(), p, a)
	default:
		a := artifact.PhotoScope{ProjectID: pid, ConsentID: oneHeader(r, "X-Consent-Id"), DeletionID: oneHeader(r, "X-Deletion-Id")}
		id := strings.TrimSuffix(op, "/content")
		if r.Method == "PUT" {
			receipt, err = s.service.PutPhoto(r.Context(), p, a, id, oneHeader(r, "Content-Type"), r.ContentLength, r.Body)
		} else {
			if !empty(w, r) {
				return
			}
			meta, body, e := s.service.OpenPhoto(r.Context(), p, a, id)
			if e != nil {
				failure(w, r, e)
				return
			}
			defer body.Close()
			w.Header().Set("Content-Type", meta.MIME)
			w.Header().Set("Content-Length", strconv.FormatInt(meta.Size, 10))
			w.Header().Set("Content-Disposition", "attachment")
			_, _ = io.Copy(w, body)
			return
		}
	}
	if err != nil {
		failure(w, r, err)
		return
	}
	output(w, 200, receipt)
}
