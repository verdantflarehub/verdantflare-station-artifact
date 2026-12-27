package httpapi

import (
	"encoding/json"
	"github.com/verdantflarehub/verdantflare-station-artifact/internal/artifact"
	"github.com/verdantflarehub/verdantflare-station-artifact/internal/storage"
	"github.com/verdantflarehub/verdantflare-station-artifact/internal/testdb"
	"github.com/verdantflarehub/verdantflare-station-artifact/migrations"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestBudgetMetadataOnly(t *testing.T) {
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
	s := &Server{service: service}
	pid := id()
	r := httptest.NewRequest("POST", "/mcp", nil)
	for _, h := range []string{"X-User-Id", "X-Organization-Id", "X-Request-Id"} {
		r.Header.Set(h, id())
	}
	r.Header.Set("X-Project-Id", pid)
	source := map[string]any{"kind": "user_edit", "project_id": pid}
	text := map[string]any{"mode": "text", "source": source, "mime": "text/plain", "text": "secret"}
	raw, _ := json.Marshal(map[string]any{"mode": "text", "source": source, "mime": "text/plain", "text": "secret", "write_id": id()})
	item, err := s.writeMCP(ctx, principal(r), raw)
	if err != nil {
		t.Fatal(err)
	}
	ref := item.(map[string]any)["version"].(artifact.Version).ContentRef
	snapshot := func() [3]int {
		var v [3]int
		if err := db.QueryRow(ctx, "SELECT (SELECT count(*) FROM station.artifact_versions),(SELECT count(*) FROM station.artifact_uploads),(SELECT count(*) FROM station.artifact_events)").Scan(&v[0], &v[1], &v[2]); err != nil {
			t.Fatal(err)
		}
		return v
	}
	before := snapshot()
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "artifact.budget", "arguments": map[string]any{"tool": "artifact.write", "arguments": text}}})
	req := httptest.NewRequest("POST", "/mcp", strings.NewReader(string(body)))
	req.Header = r.Header.Clone()
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.mcp(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"status":"free"`) || strings.Contains(rec.Body.String(), "secret") {
		t.Fatal(rec.Body.String())
	}
	hash := strings.Repeat("a", 64)
	t.Setenv("ARTIFACT_IMPORT_ORIGINS", "https://example.invalid")
	for name, args := range map[string]map[string]any{
		"artifact.read":   {"mode": "download", "content_ref": ref, "access": map[string]any{"project_id": pid, "project_revision_id": id()}},
		"artifact.delete": {"content_ref": ref, "reason": "cleanup"},
		"artifact.import": {"project_id": pid, "source_url": "https://example.invalid/secret", "expected_sha256": hash, "mime": "image/png", "size": 6},
		"artifact.lookup": {"project_id": pid, "sha256": hash, "size": 6},
		"artifact.write":  text,
	} {
		q, err := s.quote(r, name, args)
		if err != nil {
			t.Fatalf("%s %v", name, err)
		}
		data, _ := json.Marshal(q)
		body := string(data)
		if !strings.Contains(body, `"size_bytes":6`) || strings.Contains(body, "secret") || strings.Contains(body, "content_path") || !strings.Contains(body, `"points":null`) {
			t.Fatal(body)
		}
	}
	for _, args := range []map[string]any{
		{"mode": "prepare_media", "project_id": pid, "size": 6, "mime": "image/png", "sha256": hash},
		{"mode": "prepare", "source": source, "size": 6, "mime": "text/plain", "sha256": hash},
	} {
		if _, err := s.quote(r, "artifact.write", args); err != nil {
			t.Fatal(err)
		}
	}
	for _, k := range []string{"project_id", "world_draft_id"} {
		if _, err := s.quote(r, "artifact.lookup", map[string]any{k: id(), "sha256": hash, "size": 6}); err != artifact.ErrForbidden {
			t.Fatal(err)
		}
	}
	if snapshot() != before {
		t.Fatal("quote mutated ledger")
	}
}
func TestBudgetControlRejection(t *testing.T) {
	for _, key := range []string{"budget_limit", "approved", "approval", "approval_id", "budget_approved", "budgetApproved"} {
		for _, tc := range []struct {
			name, field string
			args        map[string]any
		}{
			{"artifact.write", key, map[string]any{key: nil}},
			{"artifact.budget", key, map[string]any{"tool": "artifact.delete", "arguments": map[string]any{}, key: false}},
			{"artifact.budget", "arguments." + key, map[string]any{"tool": "artifact.delete", "arguments": map[string]any{key: nil}}},
		} {
			name, args := tc.name, tc.args
			b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
			r := httptest.NewRequest("POST", "/mcp", strings.NewReader(string(b)))
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			(&Server{}).mcp(w, r)
			var resp struct {
				Result struct {
					IsError           bool
					StructuredContent struct{ Code, Field string }
				}
			}
			if json.Unmarshal(w.Body.Bytes(), &resp) != nil || !resp.Result.IsError || resp.Result.StructuredContent.Code != "unsupported_parameter" || resp.Result.StructuredContent.Field != tc.field {
				t.Fatalf("%s %s: %s", name, tc.field, w.Body.String())
			}
		}
	}
}
