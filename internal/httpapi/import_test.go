package httpapi

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/verdantflarehub/verdantflare-station-artifact/internal/artifact"
	"github.com/verdantflarehub/verdantflare-station-artifact/internal/storage"
	"github.com/verdantflarehub/verdantflare-station-artifact/internal/testdb"
	"github.com/verdantflarehub/verdantflare-station-artifact/migrations"
)

type importRoundTrip func(*http.Request) (*http.Response, error)

func (f importRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestImportFixedAndExternalMedia(t *testing.T) {
	ctx := t.Context()
	db := testdb.New(t)
	store := id()
	if err := migrations.Apply(ctx, db, store); err != nil {
		t.Fatal(err)
	}
	blobs, err := storage.NewLocal(t.TempDir(), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer blobs.Close()
	svc, err := artifact.New(ctx, db, blobs, store, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	p := artifact.Principal{OrganizationID: id(), SubjectID: id(), RequestID: id()}
	project := id()
	t.Setenv("ARTIFACT_IMPORT_ORIGINS", "https://media.example")
	s := Server{service: svc}
	invoke := func(in mediaImport) (artifact.ContentRef, error) {
		args, _ := json.Marshal(in)
		v, e := s.importMCP(ctx, p, project, args)
		if e != nil {
			return artifact.ContentRef{}, e
		}
		return v.(map[string]any)["content_ref"].(artifact.ContentRef), nil
	}
	for _, tc := range []struct{ name, mime, header string }{
		{"image", "image/png", "\x89PNG\r\n\x1a\n"},
		{"video", "video/mp4", "\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom"},
		{"music", "audio/mpeg", "ID3"},
		{"speech", "audio/wav", "RIFF\x01\x00\x00\x00WAVE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := append([]byte(tc.header), make([]byte, 520)...)
			digest := sha256.Sum256(data)
			in := mediaImport{ProjectID: project, WriteID: id(), URL: "https://media.example/content?signature=private", Size: int64(len(data)), MIME: tc.mime, SHA256: hex.EncodeToString(digest[:])}
			hits := 0
			s.importTransport = importRoundTrip(func(r *http.Request) (*http.Response, error) {
				hits++
				if r.Header.Get("Authorization") != "" || r.Header.Get("X-User-Id") != "" {
					t.Fatal("credential forwarded")
				}
				return &http.Response{StatusCode: 200, ContentLength: int64(len(data)), Header: http.Header{"Content-Type": []string{tc.mime}}, Body: io.NopCloser(bytes.NewReader(data))}, nil
			})
			ref, e := invoke(in)
			if e != nil || !ref.Valid() {
				t.Fatal(ref, e)
			}
			if _, e = svc.Prepare(ctx, p, artifact.PrepareRequest{WriteID: in.WriteID, Source: artifact.Source{Kind: "user_import", ProjectID: project}, SHA256: in.SHA256, Size: in.Size, MIME: in.MIME}); !errors.Is(e, artifact.ErrConflict) {
				t.Fatal("ordinary upload reused import", e)
			}
			again, e := invoke(in)
			if e != nil || again != ref {
				t.Fatal("replay", e)
			}
			same, e := invoke(mediaImport{ProjectID: project, RevisionID: id(), Ref: &ref})
			if e != nil || same != ref || hits != 1 {
				t.Fatal("reference copied", e, hits)
			}
			duplicate := in
			duplicate.WriteID = id()
			if _, e = invoke(duplicate); !errors.Is(e, artifact.ErrConflict) || hits != 1 {
				t.Fatal("duplicate fetched", e, hits)
			}
			redirect := in
			redirect.SHA256 = strings.Repeat("b", 64)
			redirect.WriteID = id()
			transport := s.importTransport
			s.importTransport = importRoundTrip(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host != "media.example" {
					t.Fatal("redirect followed")
				}
				return &http.Response{StatusCode: 302, Header: http.Header{"Location": {"https://other.example/file"}}, Body: http.NoBody}, nil
			})
			if _, e = invoke(redirect); !errors.Is(e, artifact.ErrDependency) {
				t.Fatal("redirect", e)
			}
			s.importTransport = transport
			in.SHA256 = strings.Repeat("a", 64)
			if _, e = invoke(in); !errors.Is(e, artifact.ErrConflict) {
				t.Fatal("conflicting replay", e)
			}
			in.WriteID = id()
			if _, e = invoke(in); !errors.Is(e, artifact.ErrInvalid) {
				t.Fatal("bad hash", e)
			}
			in.WriteID = id()
			in.Size++
			if _, e = invoke(in); !errors.Is(e, artifact.ErrInvalid) {
				t.Fatal("bad length", e)
			}
			in.WriteID = id()
			in.Size--
			in.SHA256 = strings.Repeat("c", 64)
			in.MIME = "image/jpeg"
			if _, e = invoke(in); !errors.Is(e, artifact.ErrInvalid) {
				t.Fatal("bad type", e)
			}
			in.ProjectID = id()
			if _, e = invoke(in); !errors.Is(e, artifact.ErrForbidden) {
				t.Fatal("scope mismatch", e)
			}
		})
	}
	var count int
	if err := db.QueryRow(ctx, "SELECT count(*) FROM station.artifact_versions").Scan(&count); err != nil || count != 4 {
		t.Fatal(count, err)
	}
}

func TestImportOrigin(t *testing.T) {
	t.Setenv("ARTIFACT_IMPORT_ORIGINS", "https://media.example")
	for _, raw := range []string{"http://media.example/a", "https://media.example:8080/a", "https://media.example.bad/a", "https://user@media.example/a", "https://media.example/a#anchor"} {
		if importOrigin(raw) {
			t.Fatal("unexpected origin")
		}
	}
	t.Setenv("ARTIFACT_IMPORT_ORIGINS", "")
	if importOrigin("https://media.example/a") {
		t.Fatal("unconfigured origin")
	}
}
