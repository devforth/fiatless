package server

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"fiatless/internal/app"
	appchains "fiatless/internal/app/chains"
	"fiatless/internal/config"
	"fiatless/internal/models"
	bitcoinroutes "fiatless/internal/routes/bitcoin"
	ethereumroutes "fiatless/internal/routes/ethereum"
	"fiatless/internal/routes/publicapi"
	solanaroutes "fiatless/internal/routes/solana"
	tronroutes "fiatless/internal/routes/tron"
	xrplroutes "fiatless/internal/routes/xrpl"

	"github.com/google/uuid"
	"github.com/gorilla/mux"
)

func TestActualRouterHasExactlyOnePolicyForEveryAPIMethod(t *testing.T) {
	digest := sha256.Sum256([]byte("route-walk-secret"))
	keysJSON := fmt.Sprintf(`[{"id":"walk","project_id":"00000000-0000-0000-0000-000000000001","sha256":"%s","scopes":["ledger:read"]}]`, hex.EncodeToString(digest[:]))
	a := &app.App{
		Config: &config.Config{APIAuth: config.APIAuthConfig{KeysJSON: keysJSON}},
		Chains: []appchains.Chain{allRouteFixtureChain{}},
	}
	router := newRouter(a, publicapi.NewHandler(nil, config.APICursorConfig{
		KeyID:   "test-v1",
		HMACKey: "a2tra2tra2tra2tra2tra2tra2tra2tra2tra2tra2s",
		TTL:     15 * time.Minute,
	}, config.WebhookConfig{}))
	seen := make(map[routePolicyKey]int)

	err := router.Walk(func(route *mux.Route, _ *mux.Router, _ []*mux.Route) error {
		path, err := route.GetPathTemplate()
		if err != nil || !strings.HasPrefix(path, "/api/v1") {
			return nil
		}
		methods, err := route.GetMethods()
		if err != nil {
			// Prefix/subrouter nodes have no methods; only leaf route methods are
			// part of the externally callable API surface.
			return nil
		}
		for _, method := range methods {
			key := routePolicyKey{method: method, path: path}
			if _, ok := apiRoutePolicies[key]; !ok {
				return fmt.Errorf("registered route has no policy: %s %s", method, path)
			}
			seen[key]++
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// 51 after the five chain-specific /withdraw routes were removed: the
	// generic queued-withdrawal API is the only path that moves money.
	// 53 after /wallets/{id}/balances was replaced by the project-scoped
	// /balances and webhook delivery inspection plus replay were added.
	if len(apiRoutePolicies) != 53 {
		t.Fatalf("policy count = %d, want 53", len(apiRoutePolicies))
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
	keysJSON := fmt.Sprintf(`[{"id":"mainnet","project_id":"00000000-0000-0000-0000-000000000001","sha256":"%s","scopes":["ledger:read","wallets:write","withdrawals:write","admin:sweep","admin:chains"]}]`, hex.EncodeToString(digest[:]))
	a := &app.App{
		Config: &config.Config{
			Mode:    config.ModeMainnet,
			APIAuth: config.APIAuthConfig{KeysJSON: keysJSON},
		},
		Chains: []appchains.Chain{allRouteFixtureChain{}},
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
		{http.MethodGet, "/api/v1/tokens"},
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
}

func TestLegacyTronSweepRouteIsUnmountedAndUnclassified(t *testing.T) {
	if _, classified := requiredScopes(http.MethodPost, "/api/v1/tron/start-sweeping"); classified {
		t.Fatal("legacy Tron sweep route still has an authorization policy")
	}

	digest := sha256.Sum256([]byte("tron-containment-secret"))
	keysJSON := fmt.Sprintf(`[{"id":"tron-containment","project_id":"00000000-0000-0000-0000-000000000001","sha256":"%s","scopes":["admin:sweep"]}]`, hex.EncodeToString(digest[:]))
	a := &app.App{
		Config: &config.Config{
			Mode:    config.ModeTestnet,
			APIAuth: config.APIAuthConfig{KeysJSON: keysJSON},
		},
		Chains: []appchains.Chain{allRouteFixtureChain{}},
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

type mainnetPublicRouteFixture struct{}

func (mainnetPublicRouteFixture) Register(router *mux.Router) {
	router.HandleFunc("/api/v1/networks", func(response http.ResponseWriter, _ *http.Request) {
		response.WriteHeader(http.StatusNoContent)
	}).Methods(http.MethodGet)
}

// allRouteFixtureChain mounts the real route registrars with inert dependencies.
// Registration itself does not dereference them; this lets the policy test walk
// the exact production method/templates without nodes, wallets, or a database.
type allRouteFixtureChain struct{}

func (allRouteFixtureChain) Name() string                       { return "route-fixture" }
func (allRouteFixtureChain) Config() any                        { return nil }
func (allRouteFixtureChain) ApplyProcessMode(config.Mode) error { return nil }
func (allRouteFixtureChain) BlockchainIDs() []uuid.UUID         { return nil }
func (allRouteFixtureChain) Init(appchains.Deps) (bool, error) {
	return true, nil
}
func (allRouteFixtureChain) RegisterRoutes(router *mux.Router) {
	bitcoinroutes.NewHandler(nil, nil, models.BitcoinNetwork("")).Register(router)
	ethereumroutes.NewHandler(nil, nil, nil, nil, nil).Register(router)
	tronroutes.NewHandler(nil, nil, models.TronNetwork(""), nil, nil, nil).Register(router)
	solanaroutes.NewHandler(nil, nil, models.SolanaNetwork("")).Register(router)
	xrplroutes.NewHandler(nil, nil, models.XRPLNetwork("")).Register(router)
}

var _ appchains.Chain = allRouteFixtureChain{}
var _ appchains.RouteProvider = allRouteFixtureChain{}
