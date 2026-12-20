package artifact

import (
	"bytes"
	"errors"
	"testing"
)

func TestOriginalRecoversStoredObjectWithoutSecondPut(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	data := []byte("provider original")
	r := OriginalRequest{Upload: f.request(t, data), OutputID: "clip-1"}
	r.Upload.Source = Source{Kind: "task_output", ProjectID: f.project, ServiceID: "video", RunID: "video_task_01"}
	r.Upload.MIME = "video/mp4"
	u, err := f.s.PrepareOriginal(ctx, f.p, r)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.s.Commit(ctx, f.p, u.UploadID); !errors.Is(err, ErrNotReady) {
		t.Fatal("missing object", err)
	}
	if _, err = f.s.Put(ctx, f.p, u.UploadID, bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	// Fail the index insert after the physical write, then restart the service.
	if _, err = f.db.Exec(ctx, `CREATE TRIGGER interrupt_index BEFORE INSERT ON station.artifact_versions FOR EACH STATEMENT EXECUTE FUNCTION station.artifact_reject_mutation()`); err != nil {
		t.Fatal(err)
	}
	if _, err = f.s.Commit(ctx, f.p, u.UploadID); err == nil {
		t.Fatal("index unexpectedly committed")
	}
	if _, err = f.db.Exec(ctx, "DROP TRIGGER interrupt_index ON station.artifact_versions"); err != nil {
		t.Fatal(err)
	}
	s, err := New(ctx, f.db, f.blobs, f.store, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	r.Upload.WriteID = testID(t)
	recovered, err := s.PrepareOriginal(ctx, f.p, r)
	if err != nil || recovered.UploadID != u.UploadID || recovered.ObjectID != u.ObjectID {
		t.Fatal("lost reservation", err)
	}
	v, err := s.Commit(ctx, f.p, recovered.UploadID)
	if err != nil || v.VersionID != u.VersionID || v.SHA256 != r.Upload.SHA256 || v.Size != int64(len(data)) {
		t.Fatal("fixed version", err)
	}
	if count(t, f.db, "SELECT count(*) FROM station.artifact_objects") != 1 {
		t.Fatal("duplicate object")
	}
	corrected := []byte("independent correction")
	next := f.request(t, corrected)
	next.ArtifactID = v.ArtifactID
	next.Source = r.Upload.Source
	next.MIME = r.Upload.MIME
	derived, err := s.Prepare(ctx, f.p, next)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Put(ctx, f.p, derived.UploadID, bytes.NewReader(corrected)); err != nil {
		t.Fatal(err)
	}
	v2, err := s.Commit(ctx, f.p, derived.UploadID)
	if err != nil || v2.VersionID == v.VersionID || v2.VersionNo != 2 || v2.SHA256 != next.SHA256 {
		t.Fatal("derivative", err)
	}
	if _, err = f.db.Exec(ctx, "DELETE FROM station.artifact_versions WHERE version_id=$1", v.VersionID); err == nil {
		t.Fatal("database allowed original deletion")
	}
	replay, err := s.Commit(ctx, f.p, u.UploadID)
	if err != nil || replay.ContentRef != v.ContentRef || replay.SHA256 != v.SHA256 {
		t.Fatal("original changed", err)
	}
}

func TestOriginalScopeAndConflicts(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	r := OriginalRequest{Upload: f.request(t, []byte("sample")), OutputID: "frame_1"}
	if _, err := f.s.PrepareOriginal(ctx, f.p, r); !errors.Is(err, ErrInvalid) {
		t.Fatal("accepted user edit")
	}
	r.Upload.Source = Source{Kind: "task_output", ServiceID: "image", RunID: "set_1", ProjectID: f.project}
	r.Upload.MIME = "image/png"
	u, err := f.s.PrepareOriginal(ctx, f.p, r)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.s.Prepare(ctx, f.p, r.Upload); !errors.Is(err, ErrConflict) {
		t.Fatal("ordinary upload adopted reservation")
	}
	if again, e := f.s.PrepareOriginal(ctx, f.p, r); e != nil || again.UploadID != u.UploadID {
		t.Fatal(e)
	}
	other := f.p
	other.SubjectID = f.guest
	if _, e := f.s.PrepareOriginal(ctx, other, r); !errors.Is(e, ErrForbidden) {
		t.Fatal("changed subject", e)
	}
	r.Upload.WriteID = testID(t)
	r.Upload.Source.ProjectID = testID(t)
	if _, e := f.s.PrepareOriginal(ctx, f.p, r); !errors.Is(e, ErrForbidden) {
		t.Fatal("changed project", e)
	}
	r.Upload.Source.ProjectID = f.project
	r.Upload.SHA256 = f.request(t, []byte("change")).SHA256
	if _, e := f.s.PrepareOriginal(ctx, f.p, r); !errors.Is(e, ErrConflict) {
		t.Fatal("changed digest", e)
	}
	r.OutputID = "frame_2"
	if next, e := f.s.PrepareOriginal(ctx, f.p, r); e != nil || next.UploadID == u.UploadID {
		t.Fatal("independent output", e)
	}
}
