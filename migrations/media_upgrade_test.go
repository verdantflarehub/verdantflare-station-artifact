package migrations

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/verdantflarehub/verdantflare-station-artifact/internal/testdb"
)

func TestRecentMediaUpgrade(t *testing.T) {
	db := testdb.New(t)
	ctx := t.Context()
	if _, err := db.Exec(ctx, `CREATE SCHEMA station; CREATE TABLE station.artifact_schema_migrations(version integer PRIMARY KEY, name text NOT NULL, checksum text NOT NULL, applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		t.Fatal(err)
	}
	for i, name := range []string{"0001_content_versions.sql", "0002_world_draft_retention.sql", "0003_s3_proxy_direct_delete.sql", "0004_generation_originals.sql"} {
		sql, err := files.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = db.Exec(ctx, string(sql)); err != nil {
			t.Fatal(err)
		}
		h := sha256.Sum256(sql)
		if _, err = db.Exec(ctx, "INSERT INTO station.artifact_schema_migrations(version,name,checksum) VALUES($1,$2,$3)", i+1, name, hex.EncodeToString(h[:])); err != nil {
			t.Fatal(err)
		}
	}
	store, org, user, project, asset := id(t), id(t), id(t), id(t), id(t)
	if _, err := db.Exec(ctx, "INSERT INTO station.artifact_stores(store_id) VALUES($1)", store); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, "INSERT INTO station.artifact_artifacts(artifact_id,organization_id,created_by) VALUES($1,$2,$3)", asset, org, user); err != nil {
		t.Fatal(err)
	}
	for i, mime := range []string{"image/png", "text/plain", "image/png"} {
		object := id(t)
		sha := strings.Repeat("a", 64)
		if _, err := db.Exec(ctx, "INSERT INTO station.artifact_objects(object_id,organization_id,storage_key,sha256,size) VALUES($1,$2,$3,$4,100)", object, org, "objects/"+object, sha); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(ctx, `INSERT INTO station.artifact_versions(version_id,artifact_id,organization_id,version_no,object_id,source,sha256,size,mime,created_by)
  VALUES($1,$2,$3,$4,$5,jsonb_build_object('kind','user_import','project_id',$6::text),$7,100,$8,$9)`, id(t), asset, org, i+1, object, project, sha, mime, user); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 2; i++ {
		if err := Apply(ctx, db, store); err != nil {
			t.Fatal(err)
		}
	}
	var versions, keys int
	if err := db.QueryRow(ctx, `SELECT (SELECT count(*) FROM station.artifact_versions),(SELECT count(*) FROM station.artifact_recent_media)`).Scan(&versions, &keys); err != nil || versions != 3 || keys != 1 {
		t.Fatalf("versions=%d keys=%d err=%v", versions, keys, err)
	}
}
