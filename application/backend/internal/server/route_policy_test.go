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

	"github.com/devforth/fiatless/application/backend/internal/app"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/routes"
	"github.com/devforth/fiatless/application/backend/internal/routes/publicapi"
)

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

	if len(apiRoutePolicies) != 61 {
		t.Fatalf("policy count = %d, want 61", len(apiRoutePolicies))
	}
	for key := range apiRoutePolicies {
		if seen[key] != 1 {
			t.Errorf("policy %s %s matched %d registered routes, want 1", key.method, key.path, seen[key])
		}
	}
}

func TestRoutePolicyDefinitionsHaveNoDuplicateOrEmptyEntries(t *testing.T) {
	policies := mustBuildRoutePolicies(apiRoutePolicyDefinitions)
	if len(policies) != len(apiRoutePolicyDefinitions) {
		t.Fatalf("built %d policies from %d definitions", len(policies), len(apiRoutePolicyDefinitions))
	}
	for key, scopes := range policies {
		// Only the calling key's own read needs no scope.
		open := key == routePolicyKey{method: http.MethodGet, path: "/api/v1/key"}
		if !strings.HasPrefix(key.path, "/api/v1/") || key.method == "" || (len(scopes) == 0) != open {
			t.Errorf("invalid policy: %#v => %v", key, scopes)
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

// One router in every mode: each operator door mounts on mainnet as on testnet, and no retired route
// answers on either.
func TestRouterMountsNoLegacyRoute(t *testing.T) {
	digest := sha256.Sum256([]byte("route-parity-secret"))
	keysJSON := fmt.Sprintf(`[{"id":"parity","sha256":"%s","scopes":["ledger:read","wallets:write","payouts:write","admin:sweep","admin:chains"]}]`, hex.EncodeToString(digest[:]))
	patterns := map[config.Mode][]string{}
	for _, mode := range []config.Mode{config.ModeMainnet, config.ModeTestnet} {
		router := newRouter(&app.App{
			Config: &config.Config{Mode: mode, APIAuth: config.APIAuthConfig{KeysJSON: keysJSON}},
		}, mainnetPublicRouteFixture{})
		patterns[mode] = slices.Sorted(slices.Values(router.Patterns))

		for _, legacy := range []struct{ method, path string }{
			{http.MethodPost, "/api/v1/ethereum/1/withdraw"},
			{http.MethodPost, "/api/v1/ethereum/1/start-sweeping"},
			{http.MethodPost, "/api/v1/tron/start-sweeping"},
			{http.MethodPost, "/api/v1/withdrawals"},
		} {
			response := httptest.NewRecorder()
			request := httptest.NewRequest(legacy.method, legacy.path, nil)
			request.Header.Set("Authorization", "Bearer route-parity-secret")
			router.ServeHTTP(response, request)
			if response.Code != http.StatusNotFound {
				t.Errorf("%s: %s %s status = %d, want 404", mode, legacy.method, legacy.path, response.Code)
			}
		}
	}
	if !slices.Equal(patterns[config.ModeMainnet], patterns[config.ModeTestnet]) {
		t.Fatalf("the routers differ by mode:\nmainnet %v\ntestnet %v", patterns[config.ModeMainnet],
			patterns[config.ModeTestnet])
	}
	// Listing a token, adding a network or a coin, sweeping, a network's counts and fee limits, Bitcoin evidence.
	for _, pattern := range []string{
		"GET /api/v1/networks/evm/available", "POST /api/v1/networks",
		"GET /api/v1/networks/{network_id}/assets/describe", "POST /api/v1/networks/{network_id}/assets",
		"POST /api/v1/networks/{network_id}/assets/{asset_id}/enable", "GET /api/v1/coins",
		"POST /api/v1/coins", "POST /api/v1/sweeps/sessions", "GET /api/v1/sweeps", "GET /api/v1/sweeps/assets",
		"POST /api/v1/sweeps/assets/{asset_id}", "POST /api/v1/sweeps/networks/{network_id}",
		"GET /api/v1/transactions/{id}/bitcoin-flow", "POST /api/v1/networks/{network_id}/fee-policy",
		"POST /api/v1/networks/{network_id}/confirmation-policy",
	} {
		if !slices.Contains(patterns[config.ModeMainnet], pattern) {
			t.Errorf("the mainnet router does not mount %s", pattern)
		}
	}
}

type mainnetPublicRouteFixture struct{}

func (mainnetPublicRouteFixture) Register(router *routes.Router) {
	router.HandleFunc("GET /api/v1/networks", func(response http.ResponseWriter, _ *http.Request) {
		response.WriteHeader(http.StatusNoContent)
	})
}
