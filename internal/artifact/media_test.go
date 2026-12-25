package artifact

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
)

func mediaRequest(t *testing.T, f *fixture, data []byte) PrepareRequest {
	r := f.request(t, data)
	r.Source.Kind = "user_import"
	r.MIME = "image/png"
	return r
}

func TestMediaReservationRecovery(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	body := []byte("media reservation")
	a := mediaRequest(t, f, body)
	b := a
	b.WriteID = testID(t)
	var wg sync.WaitGroup
	results := [2]MediaResult{}
	reqs := []PrepareRequest{a, b}
	for i := range reqs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var err error
			results[i], err = f.s.PrepareMedia(ctx, f.p, reqs[i])
			if err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if results[0].Status == "pending" {
		results[0], results[1] = results[1], results[0]
		a, b = b, a
	}
	owner := results[0]
	if owner.Status != "prepared" || owner.UploadID == "" || results[1].Status != "pending" || results[1].UploadID != "" {
		t.Fatal(results)
	}
	if _, err := f.s.Put(ctx, f.p, owner.UploadID, bytes.NewReader([]byte("other"))); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	if _, err := f.s.Put(ctx, f.p, owner.UploadID, bytes.NewReader(body)); err != nil {
		t.Fatal(err)
	}
	ready, err := f.s.PrepareMedia(ctx, f.p, a)
	if err != nil || ready.Status != "ready" || ready.UploadID != owner.UploadID {
		t.Fatal(ready, err)
	}
	v, err := f.s.Commit(ctx, f.p, owner.UploadID)
	if err != nil {
		t.Fatal(err)
	}
	for _, req := range reqs {
		hit, err := f.s.PrepareMedia(ctx, f.p, req)
		if err != nil || hit != MediaHit(v) {
			t.Fatal(hit, err)
		}
	}
	b.Size++
	if _, err := f.s.PrepareMedia(ctx, f.p, b); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if count(t, f.db, "SELECT count(*) FROM station.artifact_versions") != 1 || count(t, f.db, "SELECT count(*) FROM station.artifact_objects") != 1 {
		t.Fatal("duplicate storage")
	}
	if err := f.s.Delete(ctx, f.p, v.ContentRef, "test"); err != nil {
		t.Fatal(err)
	}
	hit, err := f.s.LookupMedia(ctx, f.p, f.project, a.SHA256, a.Size)
	if err != nil || hit.Status != "miss" {
		t.Fatal(hit, err)
	}
	if _, err = f.s.ResolveMedia(ctx, f.p, f.project, v.MediaID()); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
}

func TestMediaLeaseFencesOldWriter(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	body := []byte("recover")
	a := mediaRequest(t, f, body)
	first, err := f.s.PrepareMedia(ctx, f.p, a)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.db.Exec(ctx, "UPDATE station.artifact_media_claims SET expires_at=now()-interval '1 second'"); err != nil {
		t.Fatal(err)
	}
	a.WriteID = testID(t)
	next, err := f.s.PrepareMedia(ctx, f.p, a)
	if err != nil || next.Status != "prepared" || first.UploadID == next.UploadID {
		t.Fatal(next, err)
	}
	if _, err = f.s.Put(ctx, f.p, first.UploadID, bytes.NewReader(body)); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if _, err = f.s.Put(ctx, f.p, next.UploadID, bytes.NewReader(body)); err != nil {
		t.Fatal(err)
	}
	if _, err = f.s.Commit(ctx, f.p, next.UploadID); err != nil {
		t.Fatal(err)
	}
}

func TestMediaIdentityAndScope(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	save := func(text, asset string) Version {
		data := []byte(text)
		r := mediaRequest(t, f, data)
		r.Source = Source{Kind: "task_output", ProjectID: f.project, ServiceID: "image", RunID: testID(t)}
		r.ArtifactID = asset
		u, err := f.s.Prepare(ctx, f.p, r)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = f.s.Put(ctx, f.p, u.UploadID, bytes.NewReader(data)); err != nil {
			t.Fatal(err)
		}
		v, err := f.s.Commit(ctx, f.p, u.UploadID)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	v1 := save("original", "")
	v2 := save("edit", v1.ArtifactID)
	if v1.MediaID() == v2.MediaID() {
		t.Fatal("versions collapsed")
	}
	for _, v := range []Version{v1, v2} {
		got, err := f.s.ResolveMedia(ctx, f.p, f.project, v.MediaID())
		if err != nil || got.ContentRef != v.ContentRef {
			t.Fatal(got, err)
		}
		hit, err := f.s.LookupMedia(ctx, f.p, f.project, v.SHA256, v.Size)
		if err != nil || hit != MediaHit(v) {
			t.Fatal(hit, err)
		}
	}
	if _, err := f.s.ResolveMedia(ctx, f.p, f.project, v1.ArtifactID); !errors.Is(err, ErrInvalid) {
		t.Fatal("accepted logical ID", err)
	}
	if _, err := f.s.ResolveMedia(ctx, f.p, f.asset, v1.MediaID()); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	for _, p := range []Principal{{testID(t), f.p.SubjectID, testID(t)}, {f.p.OrganizationID, testID(t), testID(t)}} {
		hit, err := f.s.LookupMedia(ctx, p, f.project, v1.SHA256, v1.Size)
		if err != nil || hit.Status != "miss" {
			t.Fatal(hit, err)
		}
	}
	save("original", "")
	hit, err := f.s.LookupMedia(ctx, f.p, f.project, v1.SHA256, v1.Size)
	if err != nil || hit.Status != "ambiguous" || hit.ArtifactID != "" {
		t.Fatal(hit, err)
	}
}

func TestMediaWindowDoesNotExpireID(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	data := []byte("old")
	r := mediaRequest(t, f, data)
	u, err := f.s.PrepareMedia(ctx, f.p, r)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.s.Put(ctx, f.p, u.UploadID, bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	v, err := f.s.Commit(ctx, f.p, u.UploadID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.db.Exec(ctx, `INSERT INTO station.artifact_recent_media(organization_id,created_by,project_id,sha256,size)
 SELECT $1,$2,$3,lpad(to_hex(i),64,'0'),10 FROM generate_series(1,1999) AS i`, f.p.OrganizationID, f.p.SubjectID, f.project)
	if err != nil {
		t.Fatal(err)
	}
	data = []byte("new")
	r = mediaRequest(t, f, data)
	u, err = f.s.PrepareMedia(ctx, f.p, r)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.s.Put(ctx, f.p, u.UploadID, bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	if _, err = f.s.Commit(ctx, f.p, u.UploadID); err != nil {
		t.Fatal(err)
	}
	if count(t, f.db, "SELECT count(*) FROM station.artifact_recent_media") != 2000 {
		t.Fatal("window size")
	}
	hit, err := f.s.LookupMedia(ctx, f.p, f.project, v.SHA256, v.Size)
	if err != nil || hit.Status != "miss" {
		t.Fatal(hit, err)
	}
	got, err := f.s.ResolveMedia(ctx, f.p, f.project, v.MediaID())
	if err != nil || got.ContentRef != v.ContentRef {
		t.Fatal(got, err)
	}
	retry := mediaRequest(t, f, []byte("old"))
	if _, err = f.s.Prepare(ctx, f.p, retry); !errors.Is(err, ErrConflict) {
		t.Fatal("legacy duplicate", err)
	}
	hit, err = f.s.PrepareMedia(ctx, f.p, retry)
	if err != nil || hit != MediaHit(v) {
		t.Fatal("cold miss", hit, err)
	}
	if count(t, f.db, "SELECT count(*) FROM station.artifact_uploads") != 2 {
		t.Fatal("allocated duplicate upload")
	}
}

func TestLegacyAndMediaShareReservation(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	body := []byte("shared")
	a := mediaRequest(t, f, body)
	b := a
	b.WriteID = testID(t)
	owner, err := f.s.Prepare(ctx, f.p, a)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.s.PrepareImport(ctx, f.p, b); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if got, err := f.s.PrepareMedia(ctx, f.p, b); err != nil || got.Status != "pending" {
		t.Fatal(got, err)
	}
	if _, err = f.s.Put(ctx, f.p, owner.UploadID, bytes.NewReader(body)); err != nil {
		t.Fatal(err)
	}
	if _, err = f.db.Exec(ctx, "UPDATE station.artifact_media_claims SET expires_at=now()-interval '1 second'"); err != nil {
		t.Fatal(err)
	}
	if got, err := f.s.PrepareMedia(ctx, f.p, b); err != nil || got.Status != "pending" || got.UploadID != "" {
		t.Fatal("legacy ready exposed", got, err)
	}
	v, err := f.s.Commit(ctx, f.p, owner.UploadID)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := f.s.Prepare(ctx, f.p, a); err != nil || got.UploadID != owner.UploadID || got.State != "committed" {
		t.Fatal(got, err)
	}
	if got, err := f.s.LookupMedia(ctx, f.p, f.project, v.SHA256, v.Size); err != nil || got.Status != "miss" {
		t.Fatal("legacy import exposed", got, err)
	}
	general, err := f.s.PrepareMedia(ctx, f.p, b)
	if err != nil || general.Status != "prepared" {
		t.Fatal("legacy import adopted", general, err)
	}
	if _, err = f.s.Put(ctx, f.p, general.UploadID, bytes.NewReader(body)); err != nil {
		t.Fatal(err)
	}
	if _, err = f.s.Commit(ctx, f.p, general.UploadID); err != nil {
		t.Fatal(err)
	}
	if got, err := f.s.Prepare(ctx, f.p, a); err != nil || got.UploadID != owner.UploadID {
		t.Fatal("legacy replay after general import", got, err)
	}
	b.Size++
	if _, err = f.s.Prepare(ctx, f.p, b); !errors.Is(err, ErrConflict) {
		t.Fatal("reserved key reused", err)
	}
	if count(t, f.db, "SELECT count(*) FROM station.artifact_uploads") != 2 {
		t.Fatal("duplicate upload")
	}
}

func TestUnclaimedImportNotReusable(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	data := []byte("historical")
	r := mediaRequest(t, f, data)
	u, err := f.s.Prepare(ctx, f.p, r)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.s.Put(ctx, f.p, u.UploadID, bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	v, err := f.s.Commit(ctx, f.p, u.UploadID)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a pre-reservation import with no known reuse scope.
	if _, err = f.db.Exec(ctx, "DELETE FROM station.artifact_media_claims WHERE upload_id=$1", u.UploadID); err != nil {
		t.Fatal(err)
	}
	if got, err := f.s.LookupMedia(ctx, f.p, f.project, v.SHA256, v.Size); err != nil || got.Status != "miss" {
		t.Fatal(got, err)
	}
	r.WriteID = testID(t)
	if got, err := f.s.PrepareMedia(ctx, f.p, r); err != nil || got.Status != "prepared" {
		t.Fatal(got, err)
	}
	if _, err = f.s.Get(ctx, f.p, v.ContentRef, Access{}); err != nil {
		t.Fatal(err)
	}
}

func TestMediaRegistryBoundaries(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	data := []byte("separate permissions")
	legacy := mediaRequest(t, f, data)
	u, err := f.s.Prepare(ctx, f.p, legacy)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.s.Put(ctx, f.p, u.UploadID, bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	if _, err = f.s.CommitMedia(ctx, f.p, f.project, u.UploadID); !errors.Is(err, ErrForbidden) {
		t.Fatal("legacy commit accepted", err)
	}
	if count(t, f.db, "SELECT count(*) FROM station.artifact_versions") != 0 {
		t.Fatal("denied commit persisted")
	}
	v, err := f.s.Commit(ctx, f.p, u.UploadID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.s.ResolveMedia(ctx, f.p, f.project, v.MediaID()); !errors.Is(err, ErrNotFound) {
		t.Fatal("legacy import reclassified", err)
	}
	if _, err = f.s.Get(ctx, f.p, v.ContentRef, Access{}); err != nil {
		t.Fatal("legacy read", err)
	}
	// The gateway may have authorized a published revision in another project.
	if _, err = f.s.Get(ctx, f.p, v.ContentRef, Access{ProjectID: testID(t), RevisionID: testID(t)}); err != nil {
		t.Fatal("published legacy reference", err)
	}
	req := mediaRequest(t, f, data)
	prepared, err := f.s.PrepareMedia(ctx, f.p, req)
	if err != nil || prepared.Status != "prepared" {
		t.Fatal(prepared, err)
	}
	if _, err = f.s.Put(ctx, f.p, prepared.UploadID, bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	restarted, err := New(ctx, f.db, f.blobs, f.store, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	got, err := restarted.PrepareMedia(ctx, f.p, req)
	if err != nil || got.Status != "ready" || got.UploadID != prepared.UploadID {
		t.Fatal(got, err)
	}
	other := f.p
	other.SubjectID = f.guest
	if _, err = restarted.CommitMedia(ctx, other, f.project, prepared.UploadID); !errors.Is(err, ErrNotFound) {
		t.Fatal("other subject", err)
	}
	receipt, err := restarted.CommitMedia(ctx, f.p, f.project, got.UploadID)
	if err != nil || receipt.Status != "hit" || receipt.ArtifactID == v.MediaID() {
		t.Fatal(receipt, err)
	}
	req.WriteID = testID(t)
	req.MIME = "video/mp4"
	if _, err = restarted.PrepareMedia(ctx, f.p, req); !errors.Is(err, ErrConflict) {
		t.Fatal("MIME mismatch", err)
	}
	req.MIME = "image/png"
	if hit, err := restarted.PrepareMedia(ctx, f.p, req); err != nil || hit != receipt {
		t.Fatal(hit, err)
	}
	text := f.request(t, []byte("different"))
	text.WriteID = req.WriteID
	if _, err = restarted.Prepare(ctx, f.p, text); !errors.Is(err, ErrConflict) {
		t.Fatal("pinned key overwritten", err)
	}
	if count(t, f.db, "SELECT count(*) FROM station.artifact_uploads") != 2 {
		t.Fatal("unexpected transfer")
	}
}

func TestDraftMediaSeparateNamespace(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	data := []byte("draft fixture")
	projectReq := mediaRequest(t, f, data)
	r := projectReq
	r.Source = Source{Kind: "user_import", WorldDraftID: f.project}
	r.WriteID = testID(t)
	draft := scopeOf(r.Source)
	a, err := f.s.PrepareMedia(ctx, f.p, r)
	if err != nil || a.Status != "prepared" {
		t.Fatal(a, err)
	}
	b, err := f.s.PrepareMedia(ctx, f.p, projectReq)
	if err != nil || b.Status != "prepared" || b.UploadID == a.UploadID {
		t.Fatal(b, err)
	}
	r.WriteID = testID(t)
	if got, err := f.s.PrepareMedia(ctx, f.p, r); err != nil || got.Status != "pending" {
		t.Fatal(got, err)
	}
	if _, err = f.s.Put(ctx, f.p, a.UploadID, bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	if _, err = f.s.CommitMedia(ctx, f.p, f.project, a.UploadID); !errors.Is(err, ErrForbidden) {
		t.Fatal(err)
	}
	hit, err := f.s.CommitScopedMedia(ctx, f.p, draft, a.UploadID)
	if err != nil || hit.Status != "hit" {
		t.Fatal(hit, err)
	}
	for _, other := range []MediaScope{{ProjectID: f.project}, {WorldDraftID: testID(t)}} {
		if got, err := f.s.LookupScopedMedia(ctx, f.p, other, r.SHA256, r.Size); err != nil || got.Status != "miss" {
			t.Fatal(other, got, err)
		}
		if _, err = f.s.ResolveScopedMedia(ctx, f.p, other, hit.ArtifactID); !errors.Is(err, ErrNotFound) {
			t.Fatal(other, err)
		}
	}
	guest := f.p
	guest.SubjectID = f.guest
	if _, err = f.s.ResolveScopedMedia(ctx, guest, draft, hit.ArtifactID); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if got, err := f.s.LookupScopedMedia(ctx, f.p, draft, r.SHA256, r.Size); err != nil || got != hit {
		t.Fatal(got, err)
	}
	if _, err = f.db.Exec(ctx, "DELETE FROM station.artifact_recent_draft_media"); err != nil {
		t.Fatal(err)
	}
	if got, err := f.s.PrepareMedia(ctx, f.p, r); err != nil || got != hit {
		t.Fatal(got, err)
	}
	if count(t, f.db, "SELECT count(*) FROM station.artifact_versions") != 1 || count(t, f.db, "SELECT count(*) FROM station.artifact_uploads") != 2 {
		t.Fatal("duplicate version or transfer")
	}
}

func TestDraftMediaUpgradeRetry(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	data := []byte("saved before upgrade")
	r := mediaRequest(t, f, data)
	r.Source = Source{Kind: "user_import", WorldDraftID: f.project}
	u, err := f.s.Prepare(ctx, f.p, r)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.s.Put(ctx, f.p, u.UploadID, bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	// Model the pre-v6 upload row after a lost PUT response.
	if _, err = f.db.Exec(ctx, "DELETE FROM station.artifact_media_claims WHERE upload_id=$1", u.UploadID); err != nil {
		t.Fatal(err)
	}
	changed := r
	changed.Source.WorldDraftID = testID(t)
	if _, err = f.s.PrepareMedia(ctx, f.p, changed); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	ready, err := f.s.PrepareMedia(ctx, f.p, r)
	if err != nil || ready.Status != "ready" || ready.UploadID != u.UploadID {
		t.Fatal(ready, err)
	}
	hit, err := f.s.CommitScopedMedia(ctx, f.p, scopeOf(r.Source), u.UploadID)
	if err != nil || hit.ArtifactID != "vfa1_"+u.VersionID {
		t.Fatal(hit, err)
	}
	if got, err := f.s.PrepareMedia(ctx, f.p, r); err != nil || got != hit {
		t.Fatal(got, err)
	}
	if got, err := f.s.Prepare(ctx, f.p, r); err != nil || got.UploadID != u.UploadID || got.State != "committed" {
		t.Fatal(got, err)
	}
	if count(t, f.db, "SELECT count(*) FROM station.artifact_uploads") != 1 || count(t, f.db, "SELECT count(*) FROM station.artifact_versions") != 1 {
		t.Fatal("duplicate after upgrade")
	}
}
