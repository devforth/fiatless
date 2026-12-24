package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/apiauth"
	"github.com/devforth/fiatless/application/backend/internal/routes"
)

func TestAuthorizeAPIRejectsInvalidCredentialsIdentically(t *testing.T) {
	verifier := testVerifier(t, "valid-secret", apiauth.ScopeLedgerRead)
	tests := []struct {
		name    string
		prepare func(*http.Request)
	}{
		{name: "missing"},
		{name: "wrong scheme", prepare: func(r *http.Request) { r.Header.Set("Authorization", "Basic abc") }},
		{name: "empty bearer", prepare: func(r *http.Request) { r.Header.Set("Authorization", "Bearer") }},
		{name: "extra bearer fields", prepare: func(r *http.Request) { r.Header.Set("Authorization", "Bearer one two") }},
		{name: "wrong secret", prepare: func(r *http.Request) { r.Header.Set("Authorization", "Bearer wrong-secret") }},
		{name: "multiple headers", prepare: func(r *http.Request) {
			r.Header.Add("Authorization", "Bearer valid-secret")
			r.Header.Add("Authorization", "Bearer valid-secret")
		}},
		{name: "query alternative", prepare: func(r *http.Request) { r.URL.RawQuery = "api_key=valid-secret" }},
		{name: "custom header alternative", prepare: func(r *http.Request) { r.Header.Set("X-API-Key", "valid-secret") }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var called atomic.Int32
			router := protectedTestRouter(verifier, http.MethodGet, "/api/v1/coins", func(w http.ResponseWriter, _ *http.Request) {
				called.Add(1)
				w.WriteHeader(http.StatusNoContent)
			})
			req := httptest.NewRequest(http.MethodGet, "/api/v1/coins", nil)
			req.Header.Set("X-Request-ID", "request-test")
			if tt.prepare != nil {
				tt.prepare(req)
			}
			res := httptest.NewRecorder()

			router.ServeHTTP(res, req)

			if res.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401; body=%s", res.Code, res.Body.String())
			}
			if got := res.Header().Get("WWW-Authenticate"); got != bearerChallenge {
				t.Fatalf("WWW-Authenticate = %q, want %q", got, bearerChallenge)
			}
			if called.Load() != 0 {
				t.Fatal("protected handler was called")
			}
			assertStructuredAuthError(t, res, http.StatusUnauthorized, "authentication_required", "request-test")
		})
	}
}

func TestAuthorizeAPIAttachesPrincipal(t *testing.T) {
	verifier := testVerifier(t, "wallet-secret", apiauth.ScopeWalletsWrite)
	var called atomic.Int32
	router := protectedTestRouter(verifier, http.MethodPost, "/api/v1/wallets", func(w http.ResponseWriter, r *http.Request) {
		called.Add(1)
		principal, ok := apiauth.PrincipalFromContext(r.Context())
		if !ok || principal.KeyID() != "test-key" || !principal.HasAll(apiauth.ScopeWalletsWrite) {
			t.Errorf("principal = %#v, %v", principal, ok)
		}
		w.WriteHeader(http.StatusNoContent)
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/wallets", strings.NewReader(`{"unknown":true}`))
	req.Header.Set("Authorization", "bEaReR wallet-secret")
	res := httptest.NewRecorder()

	router.ServeHTTP(res, req)

	if res.Code != http.StatusNoContent || called.Load() != 1 {
		t.Fatalf("status=%d called=%d body=%s", res.Code, called.Load(), res.Body.String())
	}
}

func TestAuthorizeAPIFailsClosedForUnclassifiedRoute(t *testing.T) {
	verifier := testVerifier(t, "valid-secret", apiauth.ScopeLedgerRead)
	var called atomic.Int32
	router := protectedTestRouter(verifier, http.MethodGet, "/api/v1/unclassified", func(http.ResponseWriter, *http.Request) { called.Add(1) })
	req := httptest.NewRequest(http.MethodGet, "/api/v1/unclassified", nil)
	req.Header.Set("Authorization", "Bearer valid-secret")
	req.Header.Set("X-Request-ID", "policy-test")
	res := httptest.NewRecorder()

	router.ServeHTTP(res, req)

	if called.Load() != 0 {
		t.Fatalf("called=%d body=%s", called.Load(), res.Body.String())
	}
	assertStructuredAuthError(t, res, http.StatusInternalServerError, "internal_error", "policy-test")
}

// A door mounted outside /api/v1, or a public path under another method or pattern, is refused like an unlisted route.
func TestAuthorizeAPIFailsClosedForARouteOutsideThePolicyAndThePublicSet(t *testing.T) {
	verifier := testVerifier(t, "valid-secret", apiauth.ScopeLedgerRead)
	for _, pattern := range []string{"POST /admin/payouts/{id}/approve", "POST /v2/payouts", "GET /static/{file}",
		"POST /livez", "GET /readyz/detail"} {
		t.Run(pattern, func(t *testing.T) {
			var called atomic.Int32
			router := routes.NewRouter(requestID, authorizeAPI(verifier))
			router.HandleFunc(pattern, func(http.ResponseWriter, *http.Request) { called.Add(1) })
			method, path, _ := strings.Cut(strings.ReplaceAll(pattern, "{id}", "x"), " ")
			request := httptest.NewRequest(method, strings.ReplaceAll(path, "{file}", "a.svg"), nil)
			request.Header.Set("X-Request-ID", "outside-test")
			res := httptest.NewRecorder()

			router.ServeHTTP(res, request)

			if called.Load() != 0 {
				t.Fatalf("the handler ran with no key: %s", res.Body.String())
			}
			assertStructuredAuthError(t, res, http.StatusInternalServerError, "internal_error", "outside-test")
		})
	}
}

func protectedTestRouter(verifier *apiauth.Verifier, method, path string, handler http.HandlerFunc) *routes.Router {
	router := routes.NewRouter(requestID, authorizeAPI(verifier))
	router.HandleFunc(method+" "+path, handler)
	return router
}

func testVerifier(t *testing.T, secret string, scopes ...apiauth.Scope) *apiauth.Verifier {
	t.Helper()
	digest := sha256.Sum256([]byte(secret))
	quotedScopes := make([]string, len(scopes))
	for i, scope := range scopes {
		quotedScopes[i] = fmt.Sprintf("%q", scope)
	}
	raw := fmt.Sprintf(`[{"id":"test-key","sha256":"%s","scopes":[%s]}]`, hex.EncodeToString(digest[:]), strings.Join(quotedScopes, ","))
	verifier, err := apiauth.NewVerifier(raw)
	if err != nil {
		t.Fatalf("NewVerifier(): %v", err)
	}
	return verifier
}

func assertStructuredAuthError(t *testing.T, response *httptest.ResponseRecorder, status int, code, requestID string) {
	t.Helper()
	if response.Code != status {
		t.Fatalf("status = %d, want %d; body=%s", response.Code, status, response.Body.String())
	}
	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
		RequestID string `json:"request_id"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode structured response %q: %v", response.Body.String(), err)
	}
	if body.Error.Code != code || body.Error.Message == "" || body.RequestID != requestID {
		t.Fatalf("structured response = %#v, want code=%q request_id=%q", body, code, requestID)
	}
}
