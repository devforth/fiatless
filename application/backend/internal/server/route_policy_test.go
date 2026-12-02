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

	"fiatless/internal/apiauth"
	"fiatless/internal/app"
	"fiatless/internal/config"
	"fiatless/internal/routes"
	"fiatless/internal/routes/publicapi"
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

	if len(apiRoutePolicies) != 50 {
		t.Fatalf("policy count = %d, want 50", len(apiRoutePolicies))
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

func TestMainnetRouterMountsOnlyDurablePublicAPI(t *testing.T) {
	digest := sha256.Sum256([]byte("mainnet-route-secret"))
	keysJSON := fmt.Sprintf(`[{"id":"mainnet","sha256":"%s","scopes":["ledger:read","wallets:write","payouts:write","admin:sweep","admin:chains"]}]`, hex.EncodeToString(digest[:]))
	a := &app.App{
		Config: &config.Config{
			Mode:    config.ModeMainnet,
			APIAuth: config.APIAuthConfig{KeysJSON: keysJSON},
		},
	}
	router := newRouter(a, mainnetPublicRouteFixture{})

	publicRequest := httptest.NewRequest(http.MethodGet, "/api/v1/networks", nil)
	publicRequest.Header.Set("Authorization", "Bearer mainnet-route-secret")
	publicResponse := httptest.NewRecorder()
	router.ServeHTTP(publicResponse, publicRequest)
	if publicResponse.Code != http.StatusNoContent {
		t.Fatalf("durable public route status = %d, want 204", publicResponse.Code)
	}

	testnetOnlyRoutes := []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/api/v1/blockchains"},
		{http.MethodPost, "/api/v1/coins"},
		{http.MethodGet, "/api/v1/blockchains/0f9e8d7c-6b5a-4f3e-8d1c-2b3a4c5d6e7f/tokens/describe?contract=x"},
		{http.MethodPost, "/api/v1/blockchains/0f9e8d7c-6b5a-4f3e-8d1c-2b3a4c5d6e7f/assets"},
		{http.MethodPost, "/api/v1/blockchains/0f9e8d7c-6b5a-4f3e-8d1c-2b3a4c5d6e7f/assets/0f9e8d7c-6b5a-4f3e-8d1c-2b3a4c5d6e7f/enable"},
	}
	for _, route := range testnetOnlyRoutes {
		response := httptest.NewRecorder()
		request := httptest.NewRequest(route.method, route.path, nil)
		request.Header.Set("Authorization", "Bearer mainnet-route-secret")
		router.ServeHTTP(response, request)
		if response.Code != http.StatusNotFound {
			t.Errorf("%s %s status = %d, want 404", route.method, route.path, response.Code)
		}
	}

	// The owner's call: a person controls sweeping on mainnet too, under admin:sweep only.
	for _, pattern := range []string{
		"POST /api/v1/sweeps/sessions", "GET /api/v1/sweeps", "GET /api/v1/sweeps/assets",
		"POST /api/v1/sweeps/assets/{chain_asset_id}", "POST /api/v1/sweeps/networks/{network_id}",
	} {
		if !slices.Contains(router.Patterns, pattern) {
			t.Errorf("the mainnet router does not mount %s", pattern)
		}
		method, path, _ := strings.Cut(pattern, " ")
		if scopes, _ := requiredScopes(method, path); len(scopes) != 1 || scopes[0] != apiauth.ScopeAdminSweep {
			t.Errorf("%s requires %v, want admin:sweep alone", pattern, scopes)
		}
	}
	// A Bitcoin transaction's inputs and outputs read the same on mainnet, under admin:chains, and an EVM network's fee
	// limits and any network's confirmation count change there too.
	for _, pattern := range []string{
		"GET /api/v1/transactions/{id}/bitcoin-flow", "POST /api/v1/blockchains/{id}/fee-policy",
		"POST /api/v1/blockchains/{id}/confirmation-policy",
	} {
		if !slices.Contains(router.Patterns, pattern) {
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
