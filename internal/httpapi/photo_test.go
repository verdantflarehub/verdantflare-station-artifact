package httpapi

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/verdantflarehub/verdantflare-station-artifact/internal/artifact"
	"github.com/verdantflarehub/verdantflare-station-artifact/internal/storage"
	"github.com/verdantflarehub/verdantflare-station-artifact/internal/testdb"
	"github.com/verdantflarehub/verdantflare-station-artifact/migrations"
)

func TestPhotoScopedTransport(t *testing.T) {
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
	service, err := artifact.New(ctx, db, blobs, store, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	primary, tryon, studio, image := id(), id(), id(), id()
	handler, err := New(service, primary)
	if err != nil {
		t.Fatal(err)
	}
	hash := func(v string) string { sum := sha256.Sum256([]byte(v)); return hex.EncodeToString(sum[:]) }
	env := map[string]string{"ARTIFACT_TRYON_TOKEN_SHA256": hash(tryon), "ARTIFACT_STUDIO_PHOTO_TOKEN_SHA256": hash(studio), "ARTIFACT_IMAGE_PHOTO_TOKEN_SHA256": hash(image)}
	callers, err := PhotoCallers(func(k string) string { return env[k] }, primary, time.Now())
	if err != nil || len(callers) != 3 {
		t.Fatal(err)
	}
	if err = handler.WithScopedCallers(primary, callers); err != nil {
		t.Fatal(err)
	}
	p := artifact.Principal{OrganizationID: id(), SubjectID: id(), RequestID: id()}
	data := "synthetic photo"
	a := artifact.PhotoScope{ProjectID: id(), ConsentID: id(), DeletionID: id()}
	req := artifact.PhotoRequest{PhotoScope: a, SHA256: hash(data), MIME: "image/png", Size: int64(len(data))}
	call := func(code int, token, method, path string, body any, scope artifact.PhotoScope) []byte {
		t.Helper()
		var reader io.Reader
		if raw, ok := body.(string); ok {
			reader = strings.NewReader(raw)
		} else if body != nil {
			b, _ := json.Marshal(body)
			reader = bytes.NewReader(b)
		}
		r := httptest.NewRequest(method, path, reader)
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("X-Request-Id", id())
		r.Header.Set("X-User-Id", p.SubjectID)
		r.Header.Set("X-Organization-Id", p.OrganizationID)
		r.Header.Set("X-Project-Id", scope.ProjectID)
		r.Header.Set("Content-Type", "application/json")
		if method != "POST" {
			r.Header.Set("X-Consent-Id", scope.ConsentID)
			r.Header.Set("X-Deletion-Id", scope.DeletionID)
			r.Header.Set("Content-Type", req.MIME)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != code {
			t.Fatalf("%s %s got %d want %d %s", method, path, w.Code, code, w.Body.String())
		}
		return w.Body.Bytes()
	}
	prepare := func() artifact.PhotoReceipt {
		var receipt artifact.PhotoReceipt
		if err := json.Unmarshal(call(200, tryon, "POST", photoBase+"prepare", req, a), &receipt); err != nil {
			t.Fatal(err)
		}
		return receipt
	}
	for _, token := range []string{primary, studio} {
		call(403, token, "POST", photoBase+"prepare", req, a)
	}
	call(403, tryon, "POST", "/v2/artifacts/uploads", req, a)
	first := prepare()
	if first.Status != "prepared" || first != prepare() {
		t.Fatal("reservation changed")
	}
	path := photoBase + first.ArtifactID + "/content"
	for _, token := range []string{tryon, primary, image} {
		call(403, token, "PUT", path, data, a)
	}
	wrong := a
	wrong.DeletionID = id()
	call(403, studio, "PUT", path, data, wrong)
	call(400, studio, "PUT", path, strings.Repeat("x", len(data)), a)
	call(200, studio, "PUT", path, data, a)
	hit := prepare()
	if hit.Status != "hit" || first.ArtifactID != hit.ArtifactID {
		t.Fatal("lost PUT receipt")
	}
	for _, token := range []string{studio, primary} {
		call(403, token, "GET", path, nil, a)
	}
	call(403, image, "GET", path, nil, wrong)
	call(403, image, "POST", photoBase+"prepare", req, a)
	call(403, image, "POST", photoBase+"revoke", a, a)
	call(403, image, "GET", "/v2/artifacts/"+first.ArtifactID[5:]+"/content", nil, a)
	if string(call(200, image, "GET", path, nil, a)) != data {
		t.Fatal("image read")
	}
	call(403, tryon, "GET", path, nil, wrong)
	call(403, tryon, "POST", photoBase+"revoke", wrong, wrong)
	if string(call(200, tryon, "GET", path, nil, a)) != data {
		t.Fatal("content")
	}
	if v, e := service.LookupMedia(ctx, p, a.ProjectID, req.SHA256, req.Size); e != nil || v.Status != "miss" {
		t.Fatal(v, e)
	}
	if _, e := service.ResolveMedia(ctx, p, a.ProjectID, hit.ArtifactID); e != artifact.ErrNotFound {
		t.Fatal(e)
	}
	normal, e := service.PrepareMedia(ctx, p, artifact.PrepareRequest{WriteID: id(), Source: artifact.Source{Kind: "user_import", ProjectID: a.ProjectID}, SHA256: req.SHA256, Size: req.Size, MIME: req.MIME})
	if e != nil || normal.Status != "prepared" {
		t.Fatal(normal, e)
	}
	other := a
	other.ConsentID = id()
	other.DeletionID = id()
	req.PhotoScope = other
	second := prepare()
	if second.Status != "prepared" || second.ArtifactID == hit.ArtifactID {
		t.Fatal("cross consent reuse")
	}
	path2 := photoBase + second.ArtifactID + "/content"
	call(200, studio, "PUT", path2, data, other)
	call(403, tryon, "GET", path, nil, other)
	for range 2 {
		call(200, tryon, "POST", photoBase+"revoke", a, a)
	}
	req.PhotoScope = a
	call(403, tryon, "POST", photoBase+"prepare", req, a)
	call(403, image, "GET", path, nil, a)
	call(403, tryon, "GET", path, nil, a)
	call(403, studio, "PUT", path, data, a)
	if string(call(200, tryon, "GET", path2, nil, other)) != data {
		t.Fatal("sibling removed")
	}
}
