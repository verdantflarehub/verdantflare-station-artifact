package httpapi

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/verdantflarehub/verdantflare-station-artifact/internal/artifact"
	"github.com/verdantflarehub/verdantflare-station-artifact/internal/strictjson"
)

type mediaImport struct {
	ProjectID  string               `json:"project_id"`
	RevisionID string               `json:"revision_id,omitempty"`
	Ref        *artifact.ContentRef `json:"content_ref,omitempty"`
	WriteID    string               `json:"write_id,omitempty"`
	URL        string               `json:"source_url,omitempty"`
	SHA256     string               `json:"expected_sha256,omitempty"`
	Size       int64                `json:"size,omitempty"`
	MIME       string               `json:"mime,omitempty"`
}

func importOrigin(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 8192 || u.Scheme != "https" || u.User != nil || u.Hostname() == "" || strings.Contains(raw, "#") {
		return false
	}
	for _, origin := range strings.Split(os.Getenv("ARTIFACT_IMPORT_ORIGINS"), ",") {
		if strings.EqualFold(strings.TrimSpace(origin), "https://"+u.Host) {
			return true
		}
	}
	return false
}

func supportedMedia(mt string) bool {
	switch mt {
	case "image/png", "image/jpeg", "image/webp", "image/gif", "video/mp4", "video/webm", "audio/mpeg", "audio/wav", "audio/ogg", "audio/flac":
		return true
	}
	return false
}

func detectedMedia(data []byte) string {
	if bytes.HasPrefix(data, []byte("fLaC")) {
		return "audio/flac"
	}
	switch mt := http.DetectContentType(data); mt {
	case "audio/wave", "audio/x-wav":
		return "audio/wav"
	case "application/ogg":
		return "audio/ogg"
	default:
		return mt
	}
}

// Import is an Artifact operation only. Project membership and fixed revision
// access are checked upstream, before the service credential is attached.
func (s *Server) importMCP(ctx context.Context, p artifact.Principal, project string, args []byte) (any, error) {
	var in mediaImport
	if strictjson.Decode(bytes.NewReader(args), maxJSON, &in) != nil || !artifact.ValidID(in.ProjectID) {
		return nil, artifact.ErrInvalid
	}
	if project != in.ProjectID {
		return nil, artifact.ErrForbidden
	}
	var v artifact.Version
	var err error
	if in.Ref != nil {
		if !in.Ref.Valid() || !artifact.ValidID(in.RevisionID) || in.URL != "" || in.WriteID != "" || in.MIME != "" || in.Size != 0 || in.SHA256 != "" {
			return nil, artifact.ErrInvalid
		}
		version, file, openErr := s.service.Open(ctx, p, *in.Ref, artifact.Access{ProjectID: project, RevisionID: in.RevisionID})
		if openErr != nil {
			return nil, openErr
		}
		defer file.Close()
		if !supportedMedia(version.MIME) || version.Size <= 0 || version.Size > 1<<30 {
			return nil, artifact.ErrInvalid
		}
		body := bufio.NewReader(io.LimitReader(file, version.Size+1))
		sample, e := body.Peek(int(min(version.Size, 512)))
		if e != nil || detectedMedia(sample) != version.MIME {
			return nil, artifact.ErrInvalid
		}
		digest := sha256.New()
		n, e := io.Copy(digest, body)
		if e != nil || n != version.Size || hex.EncodeToString(digest.Sum(nil)) != version.SHA256 {
			return nil, artifact.ErrNotReady
		}
		v = version
	} else {
		if in.RevisionID != "" || in.Size <= 0 || in.Size > 1<<30 || !supportedMedia(in.MIME) {
			return nil, artifact.ErrInvalid
		}
		if !importOrigin(in.URL) {
			return nil, artifact.ErrForbidden
		}
		v, err = s.importExternal(ctx, p, in)
	}
	if err != nil {
		return nil, err
	}
	return map[string]any{"content_ref": v.ContentRef, "sha256": v.SHA256, "size": v.Size, "mime": v.MIME}, nil
}

func (s *Server) importExternal(ctx context.Context, p artifact.Principal, in mediaImport) (artifact.Version, error) {
	var empty artifact.Version
	upload, err := s.service.PrepareImport(ctx, p, artifact.PrepareRequest{
		WriteID: in.WriteID, Source: artifact.Source{Kind: "user_import", ProjectID: in.ProjectID},
		SHA256: in.SHA256, Size: in.Size, MIME: in.MIME,
	})
	if err != nil {
		return empty, err
	}
	// A previous attempt may have persisted the object before losing its receipt.
	v, err := s.service.Commit(ctx, p, upload.UploadID)
	if !errors.Is(err, artifact.ErrNotReady) || upload.State == "committed" {
		return v, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, in.URL, nil)
	if err != nil {
		return empty, artifact.ErrInvalid
	}
	req.Header.Set("Accept-Encoding", "identity")
	client := http.Client{Transport: s.importTransport, Timeout: 2 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(req)
	if err != nil {
		return empty, artifact.ErrDependency
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return empty, artifact.ErrDependency
	}
	mt, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if err != nil || (mt != in.MIME && mt != "application/octet-stream") || response.Uncompressed || response.Header.Get("Content-Encoding") != "" || (response.ContentLength >= 0 && response.ContentLength != in.Size) {
		return empty, artifact.ErrInvalid
	}
	body := bufio.NewReader(io.LimitReader(response.Body, in.Size+1))
	sample, err := body.Peek(int(min(in.Size, 512)))
	if err != nil || detectedMedia(sample) != in.MIME {
		return empty, artifact.ErrInvalid
	}
	if _, err = s.service.Put(ctx, p, upload.UploadID, body); err != nil {
		if errors.Is(err, artifact.ErrInvalid) || errors.Is(err, artifact.ErrConflict) {
			return empty, err
		}
		return empty, artifact.ErrDependency
	}
	return s.service.Commit(ctx, p, upload.UploadID)
}
