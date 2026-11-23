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
	router := newRouter(a, publicapi.NewHandler(nil, config.WebhookConfig{}))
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

	if len(apiRoutePolicies) != 44 {
		t.Fatalf("policy count = %d, want 44", len(apiRoutePolicies))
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
	for key := range publicErrorContractRoutes {
		if _, ok := policies[key]; !ok {
			t.Errorf("public error contract route has no authorization policy: %s %s", key.method, key.path)
		}
	}
}

func TestMainnetRouterMountsOnlyDurablePublicAPI(t *testing.T) {
	digest := sha256.Sum256([]byte("mainnet-route-secret"))
	keysJSON := fmt.Sprintf(`[{"id":"mainnet","sha256":"%s","scopes":["ledger:read","wallets:write","withdrawals:write","admin:sweep","admin:chains"]}]`, hex.EncodeToString(digest[:]))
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

	legacyRoutes := []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/api/v1/ethereum/1/withdraw"},
		{http.MethodPost, "/api/v1/ethereum/1/start-sweeping"},
		{http.MethodPost, "/api/v1/tron/start-sweeping"},
		{http.MethodPost, "/api/v1/blockchains"},
		{http.MethodPost, "/api/v1/coins"},
		{http.MethodGet, "/api/v1/transactions/0f9e8d7c-6b5a-4f3e-8d1c-2b3a4c5d6e7f/bitcoin-flow"},
		{http.MethodGet, "/api/v1/blockchains/0f9e8d7c-6b5a-4f3e-8d1c-2b3a4c5d6e7f/tokens/describe?contract=x"},
		{http.MethodPost, "/api/v1/blockchains/0f9e8d7c-6b5a-4f3e-8d1c-2b3a4c5d6e7f/assets"},
		{http.MethodPost, "/api/v1/blockchains/0f9e8d7c-6b5a-4f3e-8d1c-2b3a4c5d6e7f/assets/0f9e8d7c-6b5a-4f3e-8d1c-2b3a4c5d6e7f/enable"},
	}
	for _, legacy := range legacyRoutes {
		response := httptest.NewRecorder()
		request := httptest.NewRequest(legacy.method, legacy.path, nil)
		request.Header.Set("Authorization", "Bearer mainnet-route-secret")
		router.ServeHTTP(response, request)
		if response.Code != http.StatusNotFound {
			t.Errorf("%s %s status = %d, want 404", legacy.method, legacy.path, response.Code)
		}
	}

	// The owner's call: a person controls sweeping on mainnet too, under admin:sweep only.
	for _, pattern := range []string{
		"POST /api/v1/sweeps/sessions", "GET /api/v1/sweeps/sessions", "GET /api/v1/sweeps/assets",
		"POST /api/v1/sweeps/assets/{chain_asset_id}", "POST /api/v1/sweeps/networks/{network_id}",
		"GET /api/v1/sweeps/cases",
	} {
		if !slices.Contains(router.Patterns, pattern) {
			t.Errorf("the mainnet router does not mount %s", pattern)
		}
		method, path, _ := strings.Cut(pattern, " ")
		if scopes, _ := requiredScopes(method, path); len(scopes) != 1 || scopes[0] != apiauth.ScopeAdminSweep {
			t.Errorf("%s requires %v, want admin:sweep alone", pattern, scopes)
		}
	}
}

func TestLegacyTronSweepRouteIsUnmountedAndUnclassified(t *testing.T) {
	if _, classified := requiredScopes(http.MethodPost, "/api/v1/tron/start-sweeping"); classified {
		t.Fatal("legacy Tron sweep route still has an authorization policy")
	}

	digest := sha256.Sum256([]byte("tron-containment-secret"))
	keysJSON := fmt.Sprintf(`[{"id":"tron-containment","sha256":"%s","scopes":["admin:sweep"]}]`, hex.EncodeToString(digest[:]))
	a := &app.App{
		Config: &config.Config{
			Mode:    config.ModeTestnet,
			APIAuth: config.APIAuthConfig{KeysJSON: keysJSON},
		},
	}
	router := newRouter(a, mainnetPublicRouteFixture{})

	request := httptest.NewRequest(http.MethodPost, "/api/v1/tron/start-sweeping", strings.NewReader(`{"target_wallet":"attacker-controlled"}`))
	request.Header.Set("Authorization", "Bearer tron-containment-secret")
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)

	if response.Code != http.StatusNotFound {
		t.Fatalf("legacy Tron sweep status = %d, want 404; body=%s", response.Code, response.Body.String())
	}
}

// A wallet manager's CreateWallet writes no ownership rows, so such a route issues addresses nobody is credited for.
func TestChainSpecificCreateWalletIsUnmountedAndUnclassified(t *testing.T) {
	paths := []string{
		"/api/v1/bitcoin/create-wallet",
		"/api/v1/ethereum/{chain_id}/create-wallet",
		"/api/v1/tron/create-wallet",
		"/api/v1/solana/create-wallet",
		"/api/v1/xrpl/create-wallet",
	}
	for _, path := range paths {
		if _, classified := requiredScopes(http.MethodPost, path); classified {
			t.Errorf("chain-specific create-wallet %q still has an authorization policy", path)
		}
	}

	digest := sha256.Sum256([]byte("create-wallet-containment-secret"))
	keysJSON := fmt.Sprintf(`[{"id":"create-wallet-containment","sha256":"%s","scopes":["wallets:write"]}]`, hex.EncodeToString(digest[:]))
	a := &app.App{
		Config: &config.Config{
			Mode:    config.ModeTestnet,
			APIAuth: config.APIAuthConfig{KeysJSON: keysJSON},
		},
	}
	router := newRouter(a, mainnetPublicRouteFixture{})

	requests := []string{
		"/api/v1/bitcoin/create-wallet",
		"/api/v1/ethereum/1/create-wallet",
		"/api/v1/tron/create-wallet",
		"/api/v1/solana/create-wallet",
		"/api/v1/xrpl/create-wallet",
	}
	for _, path := range requests {
		request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"tag_id":"order-1"}`))
		request.Header.Set("Authorization", "Bearer create-wallet-containment-secret")
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)

		if response.Code != http.StatusNotFound {
			t.Errorf("POST %s status = %d, want 404; body=%s", path, response.Code, response.Body.String())
		}
	}
}

// Its TRC-20 sum read the legacy transactions table, which has no writer: a silent zero.
func TestTronBalanceRouteIsUnmountedAndUnclassified(t *testing.T) {
	if _, classified := requiredScopes(http.MethodGet, "/api/v1/tron/{address}/balance"); classified {
		t.Error("legacy Tron balance route still has an authorization policy")
	}

	digest := sha256.Sum256([]byte("tron-balance-containment-secret"))
	keysJSON := fmt.Sprintf(`[{"id":"tron-balance-containment","sha256":"%s","scopes":["ledger:read"]}]`, hex.EncodeToString(digest[:]))
	a := &app.App{
		Config: &config.Config{
			Mode:    config.ModeTestnet,
			APIAuth: config.APIAuthConfig{KeysJSON: keysJSON},
		},
	}
	router := newRouter(a, mainnetPublicRouteFixture{})

	for _, path := range []string{
		"/api/v1/tron/TXLAQ63Xg1NAzckPwKHvzw7CSEmLMEqcdj/balance",
		"/api/v1/tron/TXLAQ63Xg1NAzckPwKHvzw7CSEmLMEqcdj/balance?include_trc20=true",
	} {
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.Header.Set("Authorization", "Bearer tron-balance-containment-secret")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)

		if response.Code != http.StatusNotFound {
			t.Errorf("GET %s status = %d, want 404; body=%s", path, response.Code, response.Body.String())
		}
	}

	// Positive control: without it a router that mounted nothing would pass every assertion above.
	surviving := httptest.NewRequest(http.MethodGet, "/api/v1/coins", nil)
	surviving.Header.Set("Authorization", "Bearer tron-balance-containment-secret")
	survivingResponse := httptest.NewRecorder()
	router.ServeHTTP(survivingResponse, surviving)
	if survivingResponse.Code == http.StatusNotFound {
		t.Fatalf("GET /api/v1/coins 404s, so the 404s above prove nothing about this route")
	}
}

type mainnetPublicRouteFixture struct{}

func (mainnetPublicRouteFixture) Register(router *routes.Router) {
	router.HandleFunc("GET /api/v1/networks", func(response http.ResponseWriter, _ *http.Request) {
		response.WriteHeader(http.StatusNoContent)
	})
}
