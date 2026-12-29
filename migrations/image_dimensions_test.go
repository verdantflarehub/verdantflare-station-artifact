package migrations

import (
	"strings"
	"testing"
)

func TestImageDimensionsUpgrade(t *testing.T) {
	db := priorMediaSchema(t, 7)
	ctx := t.Context()
	store, org, owner, object, asset, version := id(t), id(t), id(t), id(t), id(t), id(t)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	sha := strings.Repeat("b", 64)
	exec("INSERT INTO station.artifact_stores(store_id) VALUES($1)", store)
	exec("INSERT INTO station.artifact_artifacts(artifact_id,organization_id,created_by) VALUES($1,$2,$3)", asset, org, owner)
	exec("INSERT INTO station.artifact_objects(object_id,organization_id,storage_key,sha256,size) VALUES($1,$2,$3,$4,123)", object, org, "objects/"+object, sha)
	exec(`INSERT INTO station.artifact_versions(version_id,artifact_id,organization_id,version_no,object_id,source,sha256,size,mime,created_by)
 VALUES($1,$2,$3,1,$4,jsonb_build_object('kind','user_import','project_id',$5::text),$6,123,'image/png',$7)`, version, asset, org, object, id(t), sha, owner)
	snapshot := func() string {
		var s string
		if err := db.QueryRow(ctx, "SELECT to_jsonb(v)::text FROM station.artifact_versions v WHERE version_id=$1", version).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	before := snapshot()
	if Check(ctx, db, store) == nil {
		t.Fatal("expected pending upgrade")
	}
	for range 2 {
		if err := Apply(ctx, db, store); err != nil {
			t.Fatal(err)
		}
		if err := Check(ctx, db, store); err != nil {
			t.Fatal(err)
		}
		var n int
		if err := db.QueryRow(ctx, "SELECT count(*) FROM station.artifact_image_dimensions").Scan(&n); err != nil || n != 0 || snapshot() != before {
			t.Fatal("unexpected backfill or mutation", err)
		}
	}
}
