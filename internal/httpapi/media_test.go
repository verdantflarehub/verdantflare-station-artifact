package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/verdantflarehub/verdantflare-station-artifact/internal/artifact"
	"github.com/verdantflarehub/verdantflare-station-artifact/internal/storage"
	"github.com/verdantflarehub/verdantflare-station-artifact/internal/testdb"
	"github.com/verdantflarehub/verdantflare-station-artifact/migrations"
)

func TestMediaMCPRoundTrip(t *testing.T) {
	t.Run("project", func(t *testing.T) { testMediaRoundTrip(t, "project_id", "revision_id", "X-Project-Id") })
	t.Run("draft", func(t *testing.T) {
		testMediaRoundTrip(t, "world_draft_id", "world_draft_revision_id", "X-World-Draft-Id")
	})
}

func testMediaRoundTrip(t *testing.T, scopeKey, revisionKey, header string) {
	ctx := context.Background()
	db := testdb.New(t)
	store, org, user, project := id(), id(), id(), id()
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
	token := strings.Repeat("m", 32)
	server, err := New(svc, token)
	if err != nil {
		t.Fatal(err)
	}
	request := func(method, path, body, scope string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-User-Id", user)
		r.Header.Set("X-Organization-Id", org)
		if scope == "studio" {
			r.Header.Set(header, project)
			r.Header.Set("X-Studio-Client", "1")
		} else if scope != "" {
			r.Header.Set(header, scope)
		}
		r.Header.Set("X-Request-Id", id())
		w := httptest.NewRecorder()
		server.ServeHTTP(w, r)
		return w
	}
	type obj = map[string]any
	call := func(name string, args obj, scope string, fail bool) obj {
		t.Helper()
		data, _ := json.Marshal(obj{"jsonrpc": "2.0", "id": 11, "method": "tools/call", "params": obj{"name": name, "arguments": args}})
		w := request("POST", "/mcp", string(data), scope)
		var resp struct {
			Result struct {
				StructuredContent obj
				IsError           bool
			}
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &resp) != nil || resp.Result.StructuredContent == nil || resp.Result.IsError != fail {
			t.Fatal(w.Code, w.Body)
		}
		return resp.Result.StructuredContent
	}
	tools := request("POST", "/mcp", `{"jsonrpc":"2.0","id":10,"method":"tools/list"}`, project)
	for _, name := range []string{"artifact.lookup", "prepare_media", "commit_media"} {
		if !strings.Contains(tools.Body.String(), name) {
			t.Fatal(name)
		}
	}
	body := "sample original"
	hash := sha256.Sum256([]byte(body))
	sha := hex.EncodeToString(hash[:])
	args := obj{scopeKey: project, "sha256": sha, "size": len(body)}
	if call("artifact.lookup", args, project, false)["status"] != "miss" {
		t.Fatal("expected miss")
	}
	call("artifact.lookup", args, id(), true)
	call("artifact.lookup", obj{scopeKey: project, "artifact_id": id()}, project, true)
	prepare := obj{scopeKey: project, "mode": "prepare_media", "write_id": id(), "mime": "image/png", "sha256": sha, "size": len(body)}
	upload := call("artifact.write", prepare, project, false)
	path, ok := upload["content_path"].(string)
	if !ok || upload["status"] != "prepared" {
		t.Fatal(upload)
	}
	scopePath := strings.TrimSuffix(path, "/content") + "/scope"
	var got obj
	response := request("GET", scopePath, "", "")
	if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &got) != nil || len(got) != 3 || got[scopeKey] != project || got["upload_id"] != upload["upload_id"] || got["size"] != float64(len(body)) {
		t.Fatal("wrong scope receipt", response.Code, got)
	}
	if request("GET", scopePath, "", "studio").Code != 403 {
		t.Fatal("client queried private upload scope")
	}
	if wrong := request("PUT", path, body, id()); wrong.Code != 403 {
		t.Fatal("wrong project PUT", wrong.Code)
	}
	if wrong := request("GET", "/v2/artifacts/uploads/"+upload["upload_id"].(string), "", id()); wrong.Code != 403 {
		t.Fatal("wrong project status", wrong.Code)
	}
	put := request("PUT", path, body, project)
	if put.Code != 200 {
		t.Fatal(put.Code, put.Body)
	}
	recovered := call("artifact.write", prepare, project, false)
	if recovered["status"] != "ready" || recovered["upload_id"] != upload["upload_id"] || len(recovered) != 2 {
		t.Fatal(recovered)
	}
	if wrong := request("POST", "/v2/artifacts/uploads/"+upload["upload_id"].(string)+"/commit", "", id()); wrong.Code != 403 {
		t.Fatal("wrong project commit", wrong.Code)
	}
	commit := obj{scopeKey: project, "mode": "commit_media", "upload_id": upload["upload_id"]}
	call("artifact.write", commit, id(), true)
	hit := call("artifact.write", commit, project, false)
	global, ok := hit["artifact_id"].(string)
	if !ok || !strings.HasPrefix(global, "vfa1_") {
		t.Fatal(hit)
	}
	events := func() int {
		t.Helper()
		var n int
		if err := db.QueryRow(ctx, "SELECT count(*) FROM station.artifact_events").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	beforeQuote := events()
	lookup := obj{"tool": "artifact.lookup", "arguments": obj{scopeKey: project, "artifact_id": global}}
	if scopeKey == "project_id" {
		post := func(input obj, scope string, want int) {
			t.Helper()
			data, _ := json.Marshal(input)
			w := request("POST", "/v2/artifacts/media/budget", string(data), scope)
			if w.Code != want || w.Header().Get("X-Request-Id") == "" {
				t.Fatal(w.Code, want)
			}
			if want == 200 {
				var q obj
				if json.Unmarshal(w.Body.Bytes(), &q) != nil || q["tool"] != "artifact.lookup" || q["status"] != "free" || q["basis"].(obj)["mime"] != "image/png" {
					t.Fatal("invalid media quote")
				}
			}
		}
		post(lookup, project, 200)
		if events() != beforeQuote {
			t.Fatal("lookup quote wrote an audit event")
		}
		wav := "test-metadata-only"
		hash := sha256.Sum256([]byte(wav))
		digest := hex.EncodeToString(hash[:])
		prepared := call("artifact.write", obj{"project_id": project, "mode": "prepare_media", "write_id": id(), "mime": "audio/wav", "sha256": digest, "size": len(wav)}, project, false)
		if w := request("PUT", prepared["content_path"].(string), wav, project); w.Code != 200 {
			t.Fatal(w.Code)
		}
		saved := call("artifact.write", obj{"project_id": project, "mode": "commit_media", "upload_id": prepared["upload_id"]}, project, false)
		audio := obj{"project_id": project, "artifact_id": saved["artifact_id"], "personal_audio_sha256": digest}
		input := obj{"tool": "artifact.lookup", "arguments": audio}
		beforeQuote = events()
		for i := 0; i < 2; i++ {
			data, _ := json.Marshal(input)
			response := request("POST", "/v2/artifacts/media/budget", string(data), project)
			var reply obj
			if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &reply) != nil || reply["basis"].(obj)["mode"] != "personal_audio" || strings.Contains(response.Body.String(), digest) {
				t.Fatal("unexpected audio quote", response.Code)
			}
		}
		call("artifact.budget", input, project, true)
		owner := user
		user = id()
		post(input, project, 403)
		user = owner
		audio["personal_audio_sha256"] = strings.Repeat("a", 64)
		post(input, project, 403)
		audio["personal_audio_sha256"] = nil
		post(input, project, 400)
		audio["artifact_id"], audio["personal_audio_sha256"] = global, sha
		post(input, project, 403)
		if events() != beforeQuote {
			t.Fatal("audio quote wrote an audit event")
		}
		post(lookup, id(), 400)
		post(obj{"tool": "artifact.delete", "arguments": obj{}}, project, 400)
		post(obj{"tool": "artifact.read", "arguments": obj{"mode": "download", "access": obj{"project_id": project}}}, project, 400)
		post(obj{"tool": "artifact.lookup", "arguments": obj{"project_id": project, "artifact_id": global, "budget_limit": nil}}, project, 400)
	}
	for i := 0; i < 2; i++ {
		quote := call("artifact.budget", lookup, project, false)
		basis, _ := quote["basis"].(obj)
		if quote["status"] != "free" || basis["size_bytes"] != float64(len(body)) || basis["mime"] != "image/png" || len(basis) != 4 {
			t.Fatal("wrong quote metadata", quote)
		}
	}
	call("artifact.budget", lookup, id(), true)
	wrongScope := id()
	call("artifact.budget", obj{"tool": "artifact.lookup", "arguments": obj{scopeKey: wrongScope, "artifact_id": global}}, wrongScope, true)
	for _, key := range []string{"budget_limit", "budget_unit", "budget_per_call", "total_budget", "price_ceiling", "points", "platform_points"} {
		for _, tc := range []struct {
			name  string
			args  obj
			field string
		}{
			{"artifact.lookup", obj{scopeKey: project, "artifact_id": global, key: nil}, key},
			{"artifact.budget", obj{"tool": "artifact.lookup", "arguments": obj{scopeKey: project, "artifact_id": global, key: nil}}, "arguments." + key},
		} {
			rejected := call(tc.name, tc.args, project, true)
			if rejected["code"] != "unsupported_parameter" || rejected["field"] != tc.field || rejected["message"] == nil {
				t.Fatal("legacy control not identified", key, rejected)
			}
		}
	}
	if events() != beforeQuote {
		t.Fatal("quote wrote an audit event")
	}
	direct := "/v2/artifacts/media/" + global + "/content"
	content := request("GET", direct, "", project)
	if scopeKey == "project_id" {
		if content.Code != 200 || content.Body.String() != body {
			t.Fatal("project service content", content.Code)
		}
	} else if content.Code != 403 {
		t.Fatal("draft content", content.Code)
	}
	for _, scope := range []string{"", id(), "studio"} {
		if got := request("GET", direct, "", scope); got.Code < 400 {
			t.Fatal("scope bypass", scope)
		}
	}
	if got := request("GET", direct+"?project_id="+project, "", project); got.Code < 400 {
		t.Fatal("unexpected query")
	}
	ref := obj{scopeKey: project, "artifact_id": global}
	for _, v := range []obj{hit, call("artifact.lookup", args, project, false), call("artifact.lookup", ref, project, false), call("artifact.write", commit, project, false), call("artifact.write", prepare, project, false)} {
		if v["artifact_id"] != global || v["sha256"] != sha || len(v) != 5 {
			t.Fatal(v)
		}
	}
	read := obj{"artifact_id": global, scopeKey: project, revisionKey: id(), "mode": "download"}
	descriptor := call("artifact.read", read, project, false)
	download, ok := descriptor["content_path"].(string)
	if !ok || descriptor["artifact_id"] != global || descriptor["version_id"] != nil {
		t.Fatal(descriptor)
	}
	if wrong := request("GET", download, "", id()); wrong.Code != 403 {
		t.Fatal("wrong download scope", wrong.Code)
	}
	otherProject := id()
	if wrong := request("GET", strings.Replace(download, project, otherProject, 1), "", otherProject); wrong.Code != 404 {
		t.Fatal("rewritten download scope", wrong.Code)
	}
	file := request("GET", download, "", project)
	if file.Code != 200 || file.Body.String() != body || sha256.Sum256(file.Body.Bytes()) != hash || file.Header().Get("ETag") != "\"sha256-"+sha+"\"" {
		t.Fatal(file.Code)
	}
	read["content_ref"] = ref
	call("artifact.read", read, project, true)
	args["artifact_id"] = global
	call("artifact.lookup", args, project, true)
	other := id()
	call("artifact.lookup", obj{scopeKey: other, "artifact_id": global}, other, true)
	for path, fields := range map[string]obj{"lookup": ref, "prepare": prepare} {
		raw, _ := json.Marshal(fields)
		w := request("POST", "/v2/artifacts/media/"+path, string(raw), project)
		var result artifact.MediaResult
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.ArtifactID != global {
			t.Fatal(w.Code, w.Body)
		}
		denied := request("POST", "/v2/artifacts/media/"+path, string(raw), id())
		if denied.Code != 403 {
			t.Fatal("wrong project accepted", path, denied.Code)
		}
	}
	raw, _ := json.Marshal(ref)
	beforeResolve := events()
	const probe = "/v2/artifacts/media/budget-ref"
	quoted := request("POST", probe, string(raw), project)
	var refs map[string]artifact.ContentRef
	if quoted.Code != 200 || json.Unmarshal(quoted.Body.Bytes(), &refs) != nil || len(refs) != 1 || !refs["content_ref"].Valid() || "vfa1_"+refs["content_ref"].VersionID != global {
		t.Fatal("budget binding", quoted.Code)
	}
	if denied := request("POST", probe, string(raw), other); denied.Code != 403 {
		t.Fatal("header mismatch", denied.Code)
	}
	if denied := request("POST", probe, strings.Replace(string(raw), project, other, 1), other); denied.Code != 404 {
		t.Fatal("foreign media", denied.Code)
	}
	if events() != beforeResolve {
		t.Fatal("quote recorded a read")
	}
	w := request("POST", "/v2/artifacts/media/resolve", string(raw), project)
	if events() != beforeResolve+1 {
		t.Fatal("normal media resolution lost its audit event")
	}
	var version artifact.Version
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &version) != nil || !version.ContentRef.Valid() || version.MediaID() != global {
		t.Fatal(w.Code, w.Body)
	}
	if scopeKey == "project_id" {
		before := events()
		for _, tc := range []struct {
			scope  string
			status int
		}{{project, 200}, {id(), 404}} {
			a := obj{"content_ref": version.ContentRef, "mode": "metadata", "access": obj{"project_id": tc.scope, "project_revision_id": id()}}
			body, _ := json.Marshal(obj{"tool": "artifact.read", "arguments": a})
			resp := request("POST", "/v2/artifacts/media/budget", string(body), tc.scope)
			if resp.Code != tc.status {
				t.Fatalf("read quote status %d want %d", resp.Code, tc.status)
			}
			if tc.status == 200 {
				var q struct {
					Basis struct {
						Size int64 `json:"size_bytes"`
						Mode string
					}
				}
				if json.Unmarshal(resp.Body.Bytes(), &q) != nil || q.Basis.Size != version.Size || q.Basis.Mode != "metadata" {
					t.Fatal("invalid read quote")
				}
			}
		}
		if events() != before {
			t.Fatal("metadata quote wrote audit record")
		}
	}
}
