package artifact

import (
	"bytes"
	"context"
	"errors"
	"github.com/verdantflarehub/verdantflare-station-artifact/internal/storage"
	"io"
	"testing"
)

type failedPhotoDelete struct{ storage.Backend }

func (failedPhotoDelete) Delete(context.Context, string) error { return ErrDependency }

func TestPhotoInterruptedTransferAndRevocation(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	data := []byte("photo fixture")
	r := f.request(t, data)
	a := PhotoScope{ProjectID: f.project, ConsentID: testID(t), DeletionID: testID(t)}
	req := PhotoRequest{a, r.SHA256, r.Size, "image/jpeg"}
	type result struct {
		v PhotoReceipt
		e error
	}
	ch := make(chan result, 8)
	for range cap(ch) {
		go func() { v, e := f.s.PreparePhoto(ctx, f.p, req); ch <- result{v, e} }()
	}
	var prepared PhotoReceipt
	for range cap(ch) {
		res := <-ch
		if res.e != nil || res.v.Status != "prepared" || prepared.ArtifactID != "" && res.v != prepared {
			t.Fatal(res)
		}
		prepared = res.v
	}
	var obj string
	if err := f.db.QueryRow(ctx, "SELECT object_id::text FROM station.artifact_tryon_photos WHERE consent_id=$1", a.ConsentID).Scan(&obj); err != nil {
		t.Fatal(err)
	}
	// The object reached durable storage but the server stopped before receipt commit.
	if _, err := f.blobs.Put(ctx, storage.Object{ID: obj, Size: r.Size, SHA256: r.SHA256}, bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	s, err := New(ctx, f.db, f.blobs, f.store, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	hit, err := s.PreparePhoto(ctx, f.p, req)
	if err != nil || hit.Status != "hit" || hit.ArtifactID != prepared.ArtifactID {
		t.Fatal(hit, err)
	}
	for _, mutation := range []func(*Principal, *PhotoScope){
		func(p *Principal, _ *PhotoScope) { p.OrganizationID = f.guest },
		func(p *Principal, _ *PhotoScope) { p.SubjectID = f.guest },
		func(_ *Principal, a *PhotoScope) { a.ProjectID = f.guest },
		func(_ *Principal, a *PhotoScope) { a.DeletionID = f.guest },
	} {
		p, scope := f.p, a
		mutation(&p, &scope)
		if _, _, e := s.OpenPhoto(ctx, p, scope, hit.ArtifactID); !errors.Is(e, ErrForbidden) {
			t.Fatal("read", e)
		}
		if _, e := s.RevokePhoto(ctx, p, scope); !errors.Is(e, ErrForbidden) {
			t.Fatal("revoke", e)
		}
	}
	changed := req
	changed.Size++
	if _, e := s.PreparePhoto(ctx, f.p, changed); !errors.Is(e, ErrConflict) {
		t.Fatal("mutation", e)
	}
	_, reader, err := s.OpenPhoto(ctx, f.p, a, hit.ArtifactID)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(reader)
	reader.Close()
	if err != nil || !bytes.Equal(data, got) {
		t.Fatal("readback")
	}
	s.blobs = failedPhotoDelete{f.blobs}
	if _, err = s.RevokePhoto(ctx, f.p, a); !errors.Is(err, ErrDependency) {
		t.Fatal(err)
	}
	if _, _, err = f.s.OpenPhoto(ctx, f.p, a, hit.ArtifactID); !errors.Is(err, ErrForbidden) {
		t.Fatal("read after failure", err)
	}
	if _, err = f.s.PreparePhoto(ctx, f.p, req); !errors.Is(err, ErrForbidden) {
		t.Fatal("resurrection", err)
	}
	if receipt, err := f.s.RevokePhoto(ctx, f.p, a); err != nil || receipt.Status != "revoked" || receipt.ArtifactID != hit.ArtifactID {
		t.Fatal(receipt, err)
	}
	if err = f.blobs.Verify(ctx, storage.Object{ID: obj, Size: r.Size, SHA256: r.SHA256}); err == nil {
		t.Fatal("object remained")
	}
	req.ConsentID = testID(t)
	req.DeletionID = testID(t)
	if _, err = f.s.RevokePhoto(ctx, f.p, req.PhotoScope); err != nil {
		t.Fatal(err)
	}
	if _, err = f.s.PreparePhoto(ctx, f.p, req); !errors.Is(err, ErrForbidden) {
		t.Fatal("late prepare", err)
	}
}
