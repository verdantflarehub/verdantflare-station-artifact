package httpapi

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"time"
)

const MaxCallerRotationWindow = 24 * time.Hour

type ScopedCallerToken struct {
	SHA256    string
	ExpiresAt *time.Time
}

type ScopedCaller struct {
	Name   string
	Tokens []ScopedCallerToken
}

type compiledScopedCaller struct {
	name   string
	tokens []compiledScopedToken
}

type compiledScopedToken struct {
	digest    [32]byte
	expiresAt *time.Time
}

// ParseWorldMCPCallerFromEnv loads the optional world-mcp Artifact caller
// digests from environment variables with <= 24h rotation window validation.
func ParseWorldMCPCallerFromEnv(getenv func(string) string, primaryServiceToken string, now time.Time) (*ScopedCaller, error) {
	return parseCaller(getenv, primaryServiceToken, now, "world-mcp", "ARTIFACT_WORLD_MCP_")
}

// ParsePhotoCraftSpecCallerFromEnv creates a dedicated metadata-only identity.
func ParsePhotoCraftSpecCallerFromEnv(getenv func(string) string, primary string, now time.Time) (*ScopedCaller, error) {
	return parseCaller(getenv, primary, now, "photocraft-spec", "ARTIFACT_PHOTOCRAFT_SPEC_")
}

func parseCaller(getenv func(string) string, primaryServiceToken string, now time.Time, name, prefix string) (*ScopedCaller, error) {
	primaryHex := strings.ToLower(strings.TrimSpace(getenv(prefix + "TOKEN_SHA256")))
	prevHex := strings.ToLower(strings.TrimSpace(getenv(prefix + "PREVIOUS_TOKEN_SHA256")))
	if primaryHex == "" && prevHex == "" {
		return nil, nil
	}
	primarySum := sha256.Sum256([]byte(primaryServiceToken))
	primaryTokenHex := hex.EncodeToString(primarySum[:])

	var tokens []ScopedCallerToken
	parseOne := func(hexStr, expEnv string, isPrevious bool) error {
		if hexStr == "" {
			return nil
		}
		if len(hexStr) != 64 {
			return errors.New(name + " artifact token sha256 must be 64 lowercase hex chars")
		}
		if _, err := hex.DecodeString(hexStr); err != nil {
			return errors.New(name + " artifact token sha256 invalid hex")
		}
		if hexStr == primaryTokenHex {
			return errors.New(name + " artifact token must not share ARTIFACT_SERVICE_TOKEN")
		}
		var exp *time.Time
		if rawExp := strings.TrimSpace(getenv(expEnv)); rawExp != "" {
			parsed, err := time.Parse(time.RFC3339, rawExp)
			if err != nil {
				return errors.New("invalid " + name + " artifact token expiry")
			}
			utc := parsed.UTC()
			if isPrevious && utc.Sub(now.UTC()) > MaxCallerRotationWindow {
				return errors.New(name + " artifact rotation window exceeds 24h")
			}
			exp = &utc
		}
		tokens = append(tokens, ScopedCallerToken{SHA256: hexStr, ExpiresAt: exp})
		return nil
	}
	if err := parseOne(primaryHex, prefix+"TOKEN_EXPIRES_AT", false); err != nil {
		return nil, err
	}
	if err := parseOne(prevHex, prefix+"PREVIOUS_TOKEN_EXPIRES_AT", true); err != nil {
		return nil, err
	}
	if len(tokens) == 0 {
		return nil, nil
	}
	return &ScopedCaller{Name: name, Tokens: tokens}, nil
}

// WithScopedCallers registers independent service callers (such as world-mcp)
// constrained to exact method/path patterns per design section 7.1.
func (s *Server) WithScopedCallers(primaryServiceToken string, callers []ScopedCaller) error {
	primaryRawSum := sha256.Sum256([]byte(primaryServiceToken))
	seen := map[[32]byte]bool{}
	compiled := make([]compiledScopedCaller, 0, len(callers))
	for _, c := range callers {
		if strings.TrimSpace(c.Name) == "" || len(c.Tokens) == 0 || len(c.Tokens) > 2 {
			return errors.New("invalid scoped caller configuration")
		}
		cc := compiledScopedCaller{name: c.Name, tokens: make([]compiledScopedToken, 0, len(c.Tokens))}
		for _, tok := range c.Tokens {
			raw, err := hex.DecodeString(strings.ToLower(strings.TrimSpace(tok.SHA256)))
			if err != nil || len(raw) != 32 {
				return errors.New("invalid scoped caller digest")
			}
			var sum [32]byte
			copy(sum[:], raw)
			if subtle.ConstantTimeCompare(sum[:], primaryRawSum[:]) == 1 {
				return errors.New("scoped caller token cannot equal primary token")
			}
			if seen[sum] {
				return errors.New("duplicate scoped credential")
			}
			seen[sum] = true
			cc.tokens = append(cc.tokens, compiledScopedToken{digest: sum, expiresAt: tok.ExpiresAt})
		}
		compiled = append(compiled, cc)
	}
	s.callers = compiled
	return nil
}

func (s *Server) authorizeScopedCaller(authHeader, method, path string, now time.Time) bool {
	if len(s.callers) == 0 || !strings.HasPrefix(authHeader, "Bearer ") {
		return false
	}
	rawToken := strings.TrimPrefix(authHeader, "Bearer ")
	if len(rawToken) < 32 || strings.ContainsAny(rawToken, " \t\r\n") {
		return false
	}
	sum := sha256.Sum256([]byte(rawToken))
	for _, c := range s.callers {
		for _, tok := range c.tokens {
			if subtle.ConstantTimeCompare(sum[:], tok.digest[:]) == 1 {
				if tok.expiresAt != nil && !now.Before(*tok.expiresAt) {
					return false
				}
				if c.name == "photocraft-spec" {
					return method == http.MethodPost && path == "/v2/artifacts/media/budget"
				}
				if strings.HasPrefix(path, photoBase) {
					role := photoRoute(method, path)
					return c.name == role || (c.name == "image-photo" && method == http.MethodGet && role == "tryon")
				}
				if c.name == "world-mcp" {
					return matchWorldMCPArtifactRoute(method, path)
				}
				return false
			}
		}
	}
	return false
}

// matchWorldMCPArtifactRoute enforces the exact 5 Artifact routes permitted for
// world-mcp in design section 7.1 (items 3, 4, and 5):
//   - GET  /v2/artifacts/{versionId}
//   - GET  /v2/artifacts/{versionId}/content
//   - POST /v2/artifacts/uploads
//   - PUT  /v2/artifacts/uploads/{uploadId}/content
//   - POST /v2/artifacts/uploads/{uploadId}/commit
func matchWorldMCPArtifactRoute(method, p string) bool {
	if strings.Contains(p, "..") || strings.Contains(p, "//") {
		return false
	}
	if method == http.MethodPost && p == "/v2/artifacts/uploads" {
		return true
	}
	if strings.HasPrefix(p, "/v2/artifacts/uploads/") {
		rest := strings.TrimPrefix(p, "/v2/artifacts/uploads/")
		parts := strings.Split(rest, "/")
		if len(parts) == 2 && parts[0] != "" && parts[0] != "uploads" {
			if method == http.MethodPut && parts[1] == "content" {
				return true
			}
			if method == http.MethodPost && parts[1] == "commit" {
				return true
			}
		}
		return false
	}
	if method == http.MethodGet && strings.HasPrefix(p, "/v2/artifacts/") {
		rest := strings.TrimPrefix(p, "/v2/artifacts/")
		parts := strings.Split(rest, "/")
		if len(parts) == 1 && parts[0] != "" && parts[0] != "uploads" && parts[0] != "retentions" && parts[0] != "legacy" {
			return true
		}
		if len(parts) == 2 && parts[0] != "" && parts[0] != "uploads" && parts[0] != "retentions" && parts[0] != "legacy" && parts[1] == "content" {
			return true
		}
	}
	return false
}
