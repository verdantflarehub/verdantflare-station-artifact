package artifact

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"image"
	"image/jpeg"
	"image/png"
	"testing"
)

func dimensionPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewRGBA(image.Rect(0, 0, w, h))); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestImageHeader(t *testing.T) {
	pngBody := dimensionPNG(t, 5, 9)
	var b bytes.Buffer
	if err := jpeg.Encode(&b, image.NewRGBA(image.Rect(0, 0, 9, 5)), nil); err != nil {
		t.Fatal(err)
	}
	// EXIF Orientation=6 must not swap the stored dimensions.
	exif := []byte("Exif\x00\x00II\x2a\x00\x08\x00\x00\x00\x01\x00\x12\x01\x03\x00\x01\x00\x00\x00\x06\x00\x00\x00\x00\x00\x00\x00")
	rotated := append([]byte{0xff, 0xd8, 0xff, 0xe1, 0, byte(len(exif) + 2)}, exif...)
	rotated = append(rotated, b.Bytes()[2:]...)
	webpBody, err := base64.StdEncoding.DecodeString("UklGRiIAAABXRUJQVlA4IBYAAAAwAQCdASoBAAEADsD+JaQAA3AAAAAA")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		mime string
		data []byte
		want ImageDimensions
	}{
		{"image/png", pngBody, ImageDimensions{5, 9}},
		{"image/jpeg", rotated, ImageDimensions{9, 5}},
		{"image/webp", webpBody, ImageDimensions{1, 1}},
		{"image/png", rotated, ImageDimensions{}},
		{"image/webp", webpBody[:20], ImageDimensions{}},
		{"image/png", pngBody[:20], ImageDimensions{}},
		{"image/jpeg", rotated[:25], ImageDimensions{}},
		{"image/gif", pngBody, ImageDimensions{}},
	} {
		if got := imageHeader(tc.data).dimensions(tc.mime, int64(len(tc.data))); got != tc.want {
			t.Errorf("%s %d bytes: %+v want %+v", tc.mime, len(tc.data), got, tc.want)
		}
	}
	var h imageHeader
	_, _ = h.Write(b.Bytes()[:2])
	for i := 0; i < 5; i++ {
		_, _ = h.Write([]byte{0xff, 0xe1, 0xff, 0xff})
		_, _ = h.Write(make([]byte, 65533))
	}
	_, _ = h.Write(b.Bytes()[2:])
	if len(h) != imageHeaderLimit || h.dimensions("image/jpeg", int64(len(h))).Width != 0 {
		t.Fatal("unbounded header")
	}
}

func TestImageDimensionsFixedVersion(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	access := Access{ProjectID: f.project, RevisionID: testID(t)}
	data := dimensionPNG(t, 13, 7)
	req := mediaRequest(t, f, data)
	u, err := f.s.PrepareMedia(ctx, f.p, req)
	if err != nil {
		t.Fatal(err)
	}
	const dims = "SELECT count(*) FROM station.artifact_image_dimensions"
	bad := bytes.Clone(data)
	bad[len(bad)-1] ^= 1
	if _, err := f.s.Put(ctx, f.p, u.UploadID, bytes.NewReader(bad)); !errors.Is(err, ErrInvalid) || count(t, f.db, dims) != 0 {
		t.Fatal("unverified metadata", err)
	}
	for range 2 {
		if _, err = f.s.Put(ctx, f.p, u.UploadID, bytes.NewReader(data)); err != nil {
			t.Fatal(err)
		}
	}
	if count(t, f.db, dims+" WHERE object_id IS NULL") != 1 {
		t.Fatal("header not staged")
	}
	restarted, err := New(ctx, f.db, f.blobs, f.store, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	v, err := restarted.Commit(ctx, f.p, u.UploadID)
	if err != nil {
		t.Fatal(err)
	}
	req.WriteID = testID(t)
	hit, err := restarted.PrepareMedia(ctx, f.p, req)
	if err != nil || hit != MediaHit(v) {
		t.Fatal("reuse", err)
	}
	second := dimensionPNG(t, 7, 13)
	edit := f.request(t, second)
	edit.ArtifactID = v.ArtifactID
	edit.MIME = "image/png"
	upload, err := f.s.Prepare(ctx, f.p, edit)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.s.Put(ctx, f.p, upload.UploadID, bytes.NewReader(second)); err != nil {
		t.Fatal(err)
	}
	v2, err := f.s.Commit(ctx, f.p, upload.UploadID)
	if err != nil {
		t.Fatal(err)
	}
	restarted.blobs = nil // Any storage call during a quote must fail this test.
	const events = "SELECT count(*) FROM station.artifact_events"
	before := count(t, f.db, events)
	for version, want := range map[Version]ImageDimensions{v: {13, 7}, v2: {7, 13}} {
		size, d, err := restarted.QuotePhotoCraftRead(ctx, f.p, version.ContentRef, access)
		if err != nil || size != version.Size || d != want {
			t.Fatalf("size %d dimensions %+v: %v", size, d, err)
		}
	}
	if count(t, f.db, events) != before {
		t.Fatal("quote recorded a read")
	}
	other := f.p
	other.OrganizationID = testID(t)
	if _, _, err = restarted.QuotePhotoCraftRead(ctx, other, v.ContentRef, access); !errors.Is(err, ErrNotFound) {
		t.Fatal("cross organization", err)
	}
	if _, err = f.db.Exec(ctx, "UPDATE station.artifact_media_claims SET state='superseded' WHERE upload_id=$1", u.UploadID); err != nil {
		t.Fatal(err)
	}
	if _, _, err = restarted.QuotePhotoCraftRead(ctx, f.p, v.ContentRef, access); !errors.Is(err, ErrNotFound) {
		t.Fatal("revoked claim", err)
	}
	if err = f.s.Delete(ctx, f.p, v2.ContentRef, "test"); err != nil || count(t, f.db, dims) != 1 {
		t.Fatal("object cleanup", err)
	}
}
