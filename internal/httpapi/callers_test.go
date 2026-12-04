package httpapi

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"testing"
	"time"
)

func testSHA256Hex(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func TestWorldMCPArtifactRouteAllowlistAndRotation(t *testing.T) {
	allowedCases := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/v2/artifacts/01950000-0000-7000-8000-000000000010"},
		{http.MethodGet, "/v2/artifacts/01950000-0000-7000-8000-000000000010/content"},
		{http.MethodPost, "/v2/artifacts/uploads"},
		{http.MethodPut, "/v2/artifacts/uploads/01950000-0000-7000-8000-000000000020/content"},
		{http.MethodPost, "/v2/artifacts/uploads/01950000-0000-7000-8000-000000000020/commit"},
	}
	for _, tc := range allowedCases {
		if !matchWorldMCPArtifactRoute(tc.method, tc.path) {
			t.Errorf("expected allowed route %s %s", tc.method, tc.path)
		}
	}

	deniedCases := []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/mcp"},
		{http.MethodDelete, "/v2/artifacts/01950000-0000-7000-8000-000000000010"},
		{http.MethodPost, "/v2/artifacts/retentions"},
		{http.MethodPost, "/v2/artifacts/retentions/inspect"},
		{http.MethodPost, "/v2/artifacts/retentions/release"},
		{http.MethodPost, "/v2/artifacts/legacy/resolve"},
		{http.MethodGet, "/v2/artifacts/uploads/01950000-0000-7000-8000-000000000020"},
		{http.MethodGet, "/v2/artifacts/uploads"},
		{http.MethodPut, "/v2/artifacts/01950000-0000-7000-8000-000000000010/content"},
	}
	for _, tc := range deniedCases {
		if matchWorldMCPArtifactRoute(tc.method, tc.path) {
			t.Errorf("expected denied route %s %s", tc.method, tc.path)
		}
	}

	const (
		primaryTok = "artifact-primary-token-0123456789abcdef"
		wmOld      = "world-mcp-artifact-old-0123456789abcdef"
		wmNew      = "world-mcp-artifact-new-0123456789abcdef"
		projectTok = "world-mcp-project-tok-0123456789abcdef0"
	)
	now := time.Now().UTC()
	futureExp := now.Add(12 * time.Hour)
	pastExp := now.Add(-1 * time.Minute)

	srv := &Server{}
	if err := srv.WithScopedCallers(primaryTok, []ScopedCaller{
		{
			Name: "world-mcp",
			Tokens: []ScopedCallerToken{
				{SHA256: testSHA256Hex(wmNew), ExpiresAt: &futureExp},
				{SHA256: testSHA256Hex(wmOld), ExpiresAt: &futureExp},
			},
		},
	}); err != nil {
		t.Fatalf("WithScopedCallers: %v", err)
	}

	if !srv.authorizeScopedCaller("Bearer "+wmNew, http.MethodPost, "/v2/artifacts/uploads", now) {
		t.Fatal("expected new token allowed on POST /v2/artifacts/uploads")
	}
	if !srv.authorizeScopedCaller("Bearer "+wmOld, http.MethodGet, "/v2/artifacts/abc/content", now) {
		t.Fatal("expected old rotation token allowed on GET /v2/artifacts/{id}/content")
	}
	if srv.authorizeScopedCaller("Bearer "+wmNew, http.MethodDelete, "/v2/artifacts/abc", now) {
		t.Fatal("expected DELETE rejected for world-mcp")
	}
	if srv.authorizeScopedCaller("Bearer "+projectTok, http.MethodPost, "/v2/artifacts/uploads", now) {
		t.Fatal("expected swapped project token rejected")
	}

	// Revoke/expire old token -> rejected while new token continues working.
	if err := srv.WithScopedCallers(primaryTok, []ScopedCaller{
		{
			Name: "world-mcp",
			Tokens: []ScopedCallerToken{
				{SHA256: testSHA256Hex(wmNew), ExpiresAt: &futureExp},
				{SHA256: testSHA256Hex(wmOld), ExpiresAt: &pastExp},
			},
		},
	}); err != nil {
		t.Fatalf("WithScopedCallers rotated: %v", err)
	}
	if srv.authorizeScopedCaller("Bearer "+wmOld, http.MethodPost, "/v2/artifacts/uploads", now) {
		t.Fatal("expired old token must be rejected")
	}
	if !srv.authorizeScopedCaller("Bearer "+wmNew, http.MethodPost, "/v2/artifacts/uploads", now) {
		t.Fatal("new token must still be allowed")
	}
}
