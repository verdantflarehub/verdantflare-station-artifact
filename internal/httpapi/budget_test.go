package httpapi

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRemovedBudget(t *testing.T) {
	tools := MCPTools()
	if len(tools) != 5 {
		t.Fatal(len(tools))
	}
	for _, tool := range tools {
		if tool.Name == "artifact.budget" {
			t.Fatal("removed tool advertised")
		}
	}
	r := httptest.NewRequest("POST", "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"artifact.budget","arguments":{}}}`))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	(&Server{}).mcp(w, r)
	if w.Code != 404 || !strings.Contains(w.Body.String(), "-32601") {
		t.Fatal(w.Code)
	}
}
func TestBudgetControlRejection(t *testing.T) {
	for _, key := range []string{"budget_limit", "approved", "approval", "approval_id", "budget_approved", "budgetApproved"} {
		for _, tc := range []struct {
			name, field string
			args        map[string]any
		}{
			{"artifact.write", key, map[string]any{key: nil}},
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
