package server

import (
	"crypto/sha256"
	"encoding/hex"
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
	seen := make(map[routePolicyKey]int)

	for _, pattern := range router.Patterns {
		method, path, _ := strings.Cut(pattern, " ")
		if !strings.HasPrefix(path, "/api/v1") {
			continue
		}
		key := routePolicyKey{method: method, path: path}
		if _, ok := apiRoutePolicies[key]; !ok {
			t.Fatalf("registered route has no policy: %s %s", method, path)
		}
		seen[key]++
	}

	if len(apiRoutePolicies) != 62 {
		t.Fatalf("policy count = %d, want 62", len(apiRoutePolicies))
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
		if !strings.HasPrefix(key.path, "/api/v1/") || key.method == "" || len(scopes) == 0 {
			t.Errorf("invalid policy: %#v => %v", key, scopes)
		}
	}
}

// One router in every mode (owner, 11-23): each operator door mounts on mainnet as on testnet, and no retired route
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
