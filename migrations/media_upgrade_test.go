package migrations

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/verdantflarehub/verdantflare-station-artifact/internal/testdb"
)

func priorMediaSchema(t *testing.T, version int) *pgxpool.Pool {
	t.Helper()
	db := testdb.New(t)
	ctx := t.Context()
	if _, err := db.Exec(ctx, `CREATE SCHEMA station; CREATE TABLE station.artifact_schema_migrations(version integer PRIMARY KEY, name text NOT NULL, checksum text NOT NULL, applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		t.Fatal(err)
	}
	names, err := fs.Glob(files, "*.sql")
	if err != nil || len(names) < version {
		t.Fatal("missing migrations", err)
	}
	for i, name := range names[:version] {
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
	return db
}

func TestRecentMediaUpgrade(t *testing.T) {
	db := priorMediaSchema(t, 4)
	ctx := t.Context()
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

func TestV5ActiveUploadSurvivesFailedPhotoMigrationAndReplay(t *testing.T) {
	db := priorMediaSchema(t, 5)
	ctx := t.Context()
	store, org, user, project, asset, upload, write := id(t), id(t), id(t), id(t), id(t), id(t), id(t)
	sha := strings.Repeat("a", 64)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("INSERT INTO station.artifact_stores(store_id) VALUES($1)", store)
	exec("INSERT INTO station.artifact_artifacts(artifact_id,organization_id,created_by) VALUES($1,$2,$3)", asset, org, user)
	exec(`INSERT INTO station.artifact_uploads(upload_id,organization_id,created_by,write_id,request_sha256,
        artifact_id,version_id,version_no,object_id,source,sha256,size,mime)
        VALUES($1,$2,$3,$4,$5,$6,$7,1,$8,jsonb_build_object('kind','user_import','project_id',$9::text),$5,100,'image/png')`,
		upload, org, user, write, sha, asset, id(t), id(t), project)
	exec(`INSERT INTO station.artifact_media_claims(upload_id,organization_id,created_by,project_id,sha256,size)
        VALUES($1,$2,$3,$4,$5,100)`, upload, org, user, project, sha)
	exec("INSERT INTO station.artifact_recent_media VALUES($1,$2,$3,$4,100,now())", org, user, project, sha)
	exec("INSERT INTO station.artifact_media_requests VALUES($1,$2,$3,$4,NULL)", org, user, write, sha)
	snapshot := func() string {
		t.Helper()
		var result string
		err := db.QueryRow(ctx, `SELECT jsonb_build_array(
            (SELECT to_jsonb(u) FROM station.artifact_uploads u),
            (SELECT to_jsonb(c)-'world_draft_id' FROM station.artifact_media_claims c),
            (SELECT to_jsonb(m) FROM station.artifact_recent_media m),
            (SELECT to_jsonb(r) FROM station.artifact_media_requests r),
            (SELECT to_jsonb(s) FROM station.artifact_stores s),
            (SELECT jsonb_agg(to_jsonb(h) ORDER BY version) FROM station.artifact_schema_migrations h WHERE version<=5)
        )::text`).Scan(&result)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	before := snapshot()
	if Check(ctx, db, store) == nil {
		t.Fatal("accepted an unmigrated store")
	}
	// Hold the name needed by 0007 so 0006 runs first and must roll back.
	exec("CREATE TABLE station.artifact_tryon_photos (marker integer)")
	var pgErr *pgconn.PgError
	if err := Apply(ctx, db, store); !errors.As(err, &pgErr) || pgErr.Code != "42P07" {
		t.Fatalf("expected duplicate table, got %v", err)
	}
	var intact bool
	err := db.QueryRow(ctx, `SELECT (SELECT count(*) FROM station.artifact_schema_migrations)=5
        AND to_regclass('station.artifact_recent_draft_media') IS NULL
        AND NOT EXISTS(SELECT 1 FROM information_schema.columns WHERE table_schema='station'
            AND table_name='artifact_media_claims' AND column_name='world_draft_id')
        AND (SELECT is_nullable='NO' FROM information_schema.columns WHERE table_schema='station'
            AND table_name='artifact_media_claims' AND column_name='project_id')`).Scan(&intact)
	if err != nil || !intact || snapshot() != before {
		t.Fatal("partial migration", err)
	}
	exec("DROP TABLE station.artifact_tryon_photos")
	for i := 0; i < 2; i++ {
		if err := Apply(ctx, db, store); err != nil {
			t.Fatal(err)
		}
		if err := Check(ctx, db, store); err != nil {
			t.Fatal(err)
		}
		if snapshot() != before {
			t.Fatal("original store or active request changed")
		}
		var empty bool
		if err := db.QueryRow(ctx, `SELECT NOT EXISTS(SELECT 1 FROM station.artifact_tryon_photos)
            AND NOT EXISTS(SELECT 1 FROM station.artifact_recent_draft_media)
            AND NOT EXISTS(SELECT 1 FROM station.artifact_media_claims WHERE world_draft_id IS NOT NULL)`).Scan(&empty); err != nil || !empty {
			t.Fatal("project leaked into new scopes", err)
		}
	}
}
