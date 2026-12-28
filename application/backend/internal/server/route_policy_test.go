package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/apiauth"
	"github.com/devforth/fiatless/application/backend/internal/app"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/routes"
	"github.com/devforth/fiatless/application/backend/internal/routes/publicapi"
)

// A key that signs: no network runs without one.
var testWebhookConfig = config.WebhookConfig{SigningKey: strings.Repeat("A", 43)}

func TestActualRouterHasExactlyOnePolicyForEveryAPIMethod(t *testing.T) {
	digest := sha256.Sum256([]byte("route-walk-secret"))
	keysJSON := fmt.Sprintf(`[{"id":"walk","sha256":"%s","scopes":["ledger:read"]}]`, hex.EncodeToString(digest[:]))
	a := &app.App{
		Config: &config.Config{APIAuth: config.APIAuthConfig{KeysJSON: keysJSON}},
	}
	router := newRouter(a, publicapi.NewHandler(nil, testWebhookConfig))
	registerHealthRoutes(router, nil)
	seen := make(map[routePolicyKey]int)
	public := map[string]int{}

	// Every pattern, wherever mounted: a door outside /api/v1 needs its policy as any other.
	for _, pattern := range router.Patterns {
		if publicRoutePatterns[pattern] {
			public[pattern]++
			continue
		}
		method, path, _ := strings.Cut(pattern, " ")
		key := routePolicyKey{method: method, path: path}
		if _, ok := apiRoutePolicies[key]; !ok {
			t.Fatalf("registered route has no policy and is not public: %s %s", method, path)
		}
		seen[key]++
	}
	for pattern := range publicRoutePatterns {
		if public[pattern] != 1 {
			t.Errorf("public route %s is mounted %d times, want 1", pattern, public[pattern])
		}
	}
	if len(publicRoutePatterns) != 3 {
		t.Fatalf("public route count = %d, want 3", len(publicRoutePatterns))
	}

	if len(apiRoutePolicies) != 65 {
		t.Fatalf("policy count = %d, want 65", len(apiRoutePolicies))
	}
	for key := range apiRoutePolicies {
		if seen[key] != 1 {
			t.Errorf("policy %s %s matched %d registered routes, want 1", key.method, key.path, seen[key])
		}
	}
}

// Any valid key reads its own id and scopes, one holding only admin:sweep too; no key and a wrong one read nothing.
func TestEveryValidKeyReadsItsOwnScopes(t *testing.T) {
	digest := func(secret string) string {
		sum := sha256.Sum256([]byte(secret))
		return hex.EncodeToString(sum[:])
	}
	keysJSON := fmt.Sprintf(`[{"id":"sweeper","sha256":"%s","scopes":["admin:sweep"]},`+
		`{"id":"console","sha256":"%s","scopes":["wallets:write","ledger:read","admin:chains"]}]`,
		digest("sweep-secret"), digest("console-secret"))
	router := newRouter(&app.App{Config: &config.Config{APIAuth: config.APIAuthConfig{KeysJSON: keysJSON}}},
		publicapi.NewHandler(nil, testWebhookConfig))
	for _, tc := range []struct {
		secret string
		status int
		id     string
		scopes []string
	}{
		{"sweep-secret", http.StatusOK, "sweeper", []string{"admin:sweep"}},
		{"console-secret", http.StatusOK, "console", []string{"admin:chains", "ledger:read", "wallets:write"}},
		{"", http.StatusUnauthorized, "", nil},
		{"wrong-secret", http.StatusUnauthorized, "", nil},
	} {
		request := httptest.NewRequest(http.MethodGet, "/api/v1/key", nil)
		if tc.secret != "" {
			request.Header.Set("Authorization", "Bearer "+tc.secret)
		}
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		if response.Code != tc.status {
			t.Fatalf("%q: status %d, want %d; body=%s", tc.secret, response.Code, tc.status, response.Body.String())
		}
		if tc.status != http.StatusOK {
			continue
		}
		var body struct {
			ID     string   `json:"id"`
			Scopes []string `json:"scopes"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body.ID != tc.id || !slices.Equal(body.Scopes, tc.scopes) {
			t.Errorf("%q read %+v, want id %s and scopes %v", tc.secret, body, tc.id, tc.scopes)
		}
	}
}

// What no documented operation shows: the public set takes no key, and an unknown path, a wrong method, a query on a
// call that takes none, a malformed id and a body not sent as JSON are refused before any read.
func TestTheRouterServesThePublicSetAndRefusesTheRest(t *testing.T) {
	router := parityRouter(publicapi.NewHandler(nil, testWebhookConfig), config.ModeMainnet).(*routes.Router)
	registerHealthRoutes(router, nil)
	const noQuery = `"message":"this call takes no query parameters"`
	for _, tc := range []struct {
		method, path, key string
		status            int
		body              string
	}{
		{"GET", "/livez", "", http.StatusOK, "ok\n"},
		{"GET", "/readyz", "", http.StatusServiceUnavailable, `"name":"readiness"`},
		{"GET", "/static/missing.txt", "", http.StatusNotFound, "404"},
		{"GET", "/api/v1/does-not-exist", parityMerchantSecret, http.StatusNotFound, "404"},
		{"DELETE", "/livez", "", http.StatusMethodNotAllowed, ""},
		{"HEAD", "/api/v1/coins", "", http.StatusMethodNotAllowed, ""},
		{"GET", "/api/v1/coins?x=1", parityMerchantSecret, http.StatusBadRequest, noQuery},
		{"GET", "/api/v1/transactions/0f9e8d7c-6b5a-4f3e-8d1c-2b3a4c5d6e7f/bitcoin-flow?x=1", parityMerchantSecret,
			http.StatusBadRequest, noQuery},
		{"POST", "/api/v1/coins", parityMerchantSecret, http.StatusUnsupportedMediaType, `"code":"unsupported_media_type"`},
		{"POST", "/api/v1/networks/x/fee-policy", parityMerchantSecret, http.StatusBadRequest, "network id must be a uuid"},
		{"POST", "/api/v1/sweeps/networks/x", paritySweepOnlySecret, http.StatusBadRequest, "invalid network id"},
		{"POST", "/api/v1/admin/payouts/x/paid-by", parityMerchantSecret, http.StatusBadRequest, `"field":"id"`},
		{"POST", "/api/v1/admin/payouts/x/release", parityMerchantSecret, http.StatusBadRequest, `"field":"id"`},
		{"POST", "/api/v1/admin/treasury-bindings/x/start-over", parityMerchantSecret, http.StatusBadRequest, `"field":"id"`},
	} {
		request := httptest.NewRequest(tc.method, tc.path, nil)
		if tc.key != "" {
			request.Header.Set("Authorization", "Bearer "+tc.key)
		}
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		if response.Code != tc.status || !strings.Contains(response.Body.String(), tc.body) {
			t.Errorf("%s %s = %d %q, want %d with %q", tc.method, tc.path, response.Code, response.Body.String(), tc.status,
				tc.body)
		}
	}
}

// Written out: a door's scope changed in the policy and the spec together agrees with itself and fails only here. The
// sweep doors' own test is TestEverySweepOperationNeedsAdminSweepAndNoMerchantScope.
func TestEachMoneyDoorKeepsItsExactScope(t *testing.T) {
	for scope, doors := range map[apiauth.Scope][]string{
		apiauth.ScopePayoutsWrite: {"/api/v1/payouts", "/api/v1/held-payments/{id}/decision"},
		apiauth.ScopeWalletsWrite: {"/api/v1/wallets"},
		apiauth.ScopeAdminChains: {
			"/api/v1/admin/payouts/{id}/approve", "/api/v1/admin/payouts/{id}/reject", "/api/v1/admin/payouts/{id}/release",
			"/api/v1/admin/payouts/{id}/fail", "/api/v1/admin/payouts/{id}/paid-by",
			"/api/v1/admin/payouts/{id}/fill-nonce-gap", "/api/v1/admin/held-payments/{id}/decision",
			"/api/v1/admin/payout-approval", "/api/v1/admin/payout-sends", "/api/v1/admin/treasury/counts",
			"/api/v1/admin/treasury-bindings/{id}/start-over", "/api/v1/admin/deposit-gaps/{id}/credit",
			"/api/v1/admin/deposit-gaps/{id}/reverse-credit",
			"/api/v1/admin/networks/{network_id}/clear-halt",
			"/api/v1/admin/networks/{network_id}/skip-unreadable",
			"/api/v1/admin/networks/{network_id}/deposit-index", "/api/v1/admin/wallets/{id}/resume-history",
			"/api/v1/admin/assets/{asset_id}/capability", "/api/v1/admin/rates/sources",
			"/api/v1/admin/webhooks/private-addresses", "/api/v1/networks/{network_id}/fee-policy",
			"/api/v1/networks/{network_id}/confirmation-policy", "/api/v1/networks/{network_id}/assets",
			"/api/v1/networks/{network_id}/assets/{asset_id}/enable", "/api/v1/coins/{id}/rate-sources",
		},
	} {
		for _, door := range doors {
			if scopes, _ := requiredScopes(http.MethodPost, door); !slices.Equal(scopes, []apiauth.Scope{scope}) {
				t.Errorf("POST %s needs %v, want %s alone", door, scopes, scope)
			}
		}
	}
}
