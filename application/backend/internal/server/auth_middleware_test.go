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

	"fiatless/internal/apiauth"

	"github.com/gorilla/mux"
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
			router := protectedTestRouter(verifier, http.MethodGet, "/api/v1/tokens", func(w http.ResponseWriter, _ *http.Request) {
				called.Add(1)
				w.WriteHeader(http.StatusNoContent)
			})
			req := httptest.NewRequest(http.MethodGet, "/api/v1/tokens", nil)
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
			assertErrorResponse(t, res, "unauthorized", "request-test")
		})
	}
}

func TestAuthorizeAPIAttachesPrincipal(t *testing.T) {
	verifier := testVerifier(t, "wallet-secret", apiauth.ScopeWalletsWrite)
	var called atomic.Int32
	router := protectedTestRouter(verifier, http.MethodPost, "/api/v1/bitcoin/create-wallet", func(w http.ResponseWriter, r *http.Request) {
		called.Add(1)
		principal, ok := apiauth.PrincipalFromContext(r.Context())
		if !ok || principal.KeyID() != "test-key" || !principal.HasAll(apiauth.ScopeWalletsWrite) {
			t.Errorf("principal = %#v, %v", principal, ok)
		}
		if principal.ProjectID().String() != "00000000-0000-0000-0000-000000000001" {
			t.Errorf("principal project = %s", principal.ProjectID())
		}
		w.WriteHeader(http.StatusNoContent)
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/bitcoin/create-wallet", strings.NewReader(`{"unknown":true}`))
	req.Header.Set("Authorization", "bEaReR wallet-secret")
	res := httptest.NewRecorder()

	router.ServeHTTP(res, req)

	if res.Code != http.StatusNoContent || called.Load() != 1 {
		t.Fatalf("status=%d called=%d body=%s", res.Code, called.Load(), res.Body.String())
	}
}

func TestAuthorizeAPIPublicContractUsesStructuredErrors(t *testing.T) {
	t.Run("authentication", func(t *testing.T) {
		verifier := testVerifier(t, "reader-secret", apiauth.ScopeLedgerRead)
		router := protectedTestRouter(verifier, http.MethodGet, "/api/v1/networks", func(http.ResponseWriter, *http.Request) {
			t.Fatal("public handler was called without authentication")
		})
		request := httptest.NewRequest(http.MethodGet, "/api/v1/networks", nil)
		request.Header.Set("X-Request-ID", "public-auth")
		response := httptest.NewRecorder()

		router.ServeHTTP(response, request)

		assertStructuredAuthError(t, response, http.StatusUnauthorized, "authentication_required", "public-auth")
		if response.Header().Get("WWW-Authenticate") != bearerChallenge {
			t.Fatalf("WWW-Authenticate = %q", response.Header().Get("WWW-Authenticate"))
		}
	})

	t.Run("authorization", func(t *testing.T) {
		verifier := testVerifier(t, "reader-secret", apiauth.ScopeLedgerRead)
		router := protectedTestRouter(verifier, http.MethodPost, "/api/v1/wallets", func(http.ResponseWriter, *http.Request) {
			t.Fatal("public handler was called without its scope")
		})
		request := httptest.NewRequest(http.MethodPost, "/api/v1/wallets", nil)
		request.Header.Set("Authorization", "Bearer reader-secret")
		request.Header.Set("X-Request-ID", "public-scope")
		response := httptest.NewRecorder()

		router.ServeHTTP(response, request)

		assertStructuredAuthError(t, response, http.StatusForbidden, "permission_denied", "public-scope")
		if response.Header().Get("WWW-Authenticate") != "" {
			t.Fatal("forbidden response unexpectedly included a Bearer challenge")
		}
	})
}

func TestAuthorizeAPIRunsBeforeHandlerOrDecoder(t *testing.T) {
	verifier := testVerifier(t, "wallet-secret", apiauth.ScopeWalletsWrite)
	var called atomic.Int32
	router := protectedTestRouter(verifier, http.MethodPost, "/api/v1/bitcoin/create-wallet", func(w http.ResponseWriter, _ *http.Request) {
		called.Add(1)
		http.Error(w, "decoder reached", http.StatusBadRequest)
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/bitcoin/create-wallet", strings.NewReader(`{"malformed"`))
	res := httptest.NewRecorder()

	router.ServeHTTP(res, req)

	if res.Code != http.StatusUnauthorized || called.Load() != 0 {
		t.Fatalf("status=%d called=%d body=%s", res.Code, called.Load(), res.Body.String())
	}
}

func TestAuthorizeAPIEnforcesScopeIsolation(t *testing.T) {
	tests := []struct {
		name        string
		granted     apiauth.Scope
		method      string
		pathPattern string
		requestPath string
	}{
		{name: "reader cannot allocate wallet", granted: apiauth.ScopeLedgerRead, method: http.MethodPost, pathPattern: "/api/v1/bitcoin/create-wallet", requestPath: "/api/v1/bitcoin/create-wallet"},
		{name: "reader cannot withdraw", granted: apiauth.ScopeLedgerRead, method: http.MethodPost, pathPattern: "/api/v1/withdrawals", requestPath: "/api/v1/withdrawals"},
		{name: "wallet writer cannot withdraw", granted: apiauth.ScopeWalletsWrite, method: http.MethodPost, pathPattern: "/api/v1/withdrawals", requestPath: "/api/v1/withdrawals"},
		{name: "sweeper cannot configure chain", granted: apiauth.ScopeAdminSweep, method: http.MethodPost, pathPattern: "/api/v1/blockchains", requestPath: "/api/v1/blockchains"},
		{name: "chain admin cannot access sweep administration", granted: apiauth.ScopeAdminChains, method: http.MethodGet, pathPattern: "/api/v1/tron/main-wallet/address", requestPath: "/api/v1/tron/main-wallet/address"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			verifier := testVerifier(t, "scoped-secret", tt.granted)
			var called atomic.Int32
			router := protectedTestRouter(verifier, tt.method, tt.pathPattern, func(http.ResponseWriter, *http.Request) { called.Add(1) })
			req := httptest.NewRequest(tt.method, tt.requestPath, nil)
			req.Header.Set("Authorization", "Bearer scoped-secret")
			res := httptest.NewRecorder()

			router.ServeHTTP(res, req)

			if res.Code != http.StatusForbidden || called.Load() != 0 {
				t.Fatalf("status=%d called=%d body=%s", res.Code, called.Load(), res.Body.String())
			}
			if got := res.Header().Get("WWW-Authenticate"); got != "" {
				t.Fatalf("403 unexpectedly challenged with %q", got)
			}
		})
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

	if res.Code != http.StatusInternalServerError || called.Load() != 0 {
		t.Fatalf("status=%d called=%d body=%s", res.Code, called.Load(), res.Body.String())
	}
	assertErrorResponse(t, res, "internal error", "policy-test")
}

func TestAuthorizeAPILeavesNonAPIRoutesPublicAndUnknownPathsUnchanged(t *testing.T) {
	verifier := testVerifier(t, "valid-secret", apiauth.ScopeLedgerRead)
	router := mux.NewRouter()
	router.Use(requestID, authorizeAPI(verifier, nil))
	router.HandleFunc("/static/example.txt", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }).Methods(http.MethodGet)

	public := httptest.NewRecorder()
	router.ServeHTTP(public, httptest.NewRequest(http.MethodGet, "/static/example.txt", nil))
	if public.Code != http.StatusNoContent {
		t.Fatalf("public status = %d", public.Code)
	}

	unknown := httptest.NewRecorder()
	router.ServeHTTP(unknown, httptest.NewRequest(http.MethodGet, "/does-not-exist", nil))
	if unknown.Code != http.StatusNotFound {
		t.Fatalf("unknown status = %d, want 404", unknown.Code)
	}
}

func protectedTestRouter(verifier *apiauth.Verifier, method, path string, handler http.HandlerFunc) *mux.Router {
	router := mux.NewRouter()
	router.Use(requestID, authorizeAPI(verifier, nil))
	router.HandleFunc(path, handler).Methods(method)
	return router
}

func testVerifier(t *testing.T, secret string, scopes ...apiauth.Scope) *apiauth.Verifier {
	t.Helper()
	digest := sha256.Sum256([]byte(secret))
	quotedScopes := make([]string, len(scopes))
	for i, scope := range scopes {
		quotedScopes[i] = fmt.Sprintf("%q", scope)
	}
	raw := fmt.Sprintf(`[{"id":"test-key","project_id":"00000000-0000-0000-0000-000000000001","sha256":"%s","scopes":[%s]}]`, hex.EncodeToString(digest[:]), strings.Join(quotedScopes, ","))
	verifier, err := apiauth.NewVerifier(raw)
	if err != nil {
		t.Fatalf("NewVerifier(): %v", err)
	}
	return verifier
}

func assertErrorResponse(t *testing.T, res *httptest.ResponseRecorder, wantError, wantRequestID string) {
	t.Helper()
	var body struct {
		Error     string `json:"error"`
		RequestID string `json:"request_id"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode response %q: %v", res.Body.String(), err)
	}
	if body.Error != wantError || body.RequestID != wantRequestID {
		t.Fatalf("response = %#v, want error=%q request_id=%q", body, wantError, wantRequestID)
	}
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
