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
	"fiatless/internal/routes"
	bitcoinroutes "fiatless/internal/routes/bitcoin"
	ethereumroutes "fiatless/internal/routes/ethereum"
	"fiatless/internal/routes/publicapi"
	solanaroutes "fiatless/internal/routes/solana"
	tronroutes "fiatless/internal/routes/tron"
	xrplroutes "fiatless/internal/routes/xrpl"

	"github.com/google/uuid"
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

	// 51 after the five chain-specific /withdraw routes were removed: the
	// generic queued-withdrawal API is the only path that moves money.
	// 53 after /wallets/{id}/balances was replaced by the project-scoped
	// /balances and webhook delivery inspection plus replay were added.
	// 48 after the five chain-specific /create-wallet routes were removed:
	// they issued addresses canonical ingestion could never credit.
	// 47 after GET /tron/{address}/balance was removed: its TRC-20 half summed
	// the legacy `transactions` table, which no longer has any writer.
	// 48 after shared reference rates were added.
	// 49 after an operator could suspend and restore one rate source.
	// 54: 49 before the console could create a coin (POST /coins, +1) or drive
	// the sweep control plane (open a session now, list sessions, list assets
	// with their gate, flip one gate: +4).
	// 57 after the console could list a token (describe a contract, admit it,
	// enable it: +3).
	if len(apiRoutePolicies) != 57 {
		t.Fatalf("policy count = %d, want 57", len(apiRoutePolicies))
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
		{http.MethodPost, "/api/v1/coins"},
		{http.MethodGet, "/api/v1/tokens"},
		// The sweep control plane is operator tooling; ADR 0003 keeps it off
		// the merchant contract, so mainnet does not mount it.
		{http.MethodPost, "/api/v1/sweeps/sessions"},
		{http.MethodPost, "/api/v1/sweeps/assets/0f9e8d7c-6b5a-4f3e-8d1c-2b3a4c5d6e7f"},
		// Token listing on mainnet is the CLI's: docs/runbooks/listing-a-token.md.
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

// TestChainSpecificCreateWalletIsUnmountedAndUnclassified.
//
// Every chain group used to expose POST .../create-wallet. The handler called
// the wallet manager's CreateWallet, which writes a `wallets` row and NOTHING
// else — no deposit_wallets row and no deposit_wallet_requested_assets row.
// Canonical ingestion resolves ownership in chainsync/canonical/writer.go
// resolveWallet, which INNER-joins both of those tables; on no match it returns
// (nil, nil) and the chain effect is recorded with a NULL wallet_id. No error,
// no log. So the route returned 200 with a real derived address whose deposits
// could never be credited to anyone — not late, never, and silently.
//
// The chain-neutral POST /api/v1/wallets is the only way to issue a deposit
// address: it goes through walletallocation and writes the ownership rows in
// the same transaction as the wallet. This test fails if any chain remounts its
// own create-wallet route, and again if a policy is added back for one — a
// route with no policy fails closed with a 500, which would otherwise read like
// an ordinary bug rather than the return of a money-loss defect.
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
	keysJSON := fmt.Sprintf(`[{"id":"create-wallet-containment","project_id":"00000000-0000-0000-0000-000000000001","sha256":"%s","scopes":["wallets:write"]}]`, hex.EncodeToString(digest[:]))
	a := &app.App{
		Config: &config.Config{
			Mode:    config.ModeTestnet,
			APIAuth: config.APIAuthConfig{KeysJSON: keysJSON},
		},
		Chains: []appchains.Chain{allRouteFixtureChain{}},
	}
	router := newRouter(a, mainnetPublicRouteFixture{})

	// Concrete request paths, not the mux templates above: this asserts nothing
	// answers the URL a merchant would actually call.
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

// TestTronBalanceRouteIsUnmountedAndUnclassified.
//
// GET /api/v1/tron/{address}/balance answered `include_trc20=true` by summing
// the legacy `transactions` table through SQLWalletRepository.Balance. Deleting
// the superseded ingestion generation removed every writer of that table
// (tasks/tron/blocks.go, tasks/solana/transactions.go, walletsync/engine.go), so
// the sum became a permanent COALESCE(SUM(amount), 0) = 0 for every TRC-20
// token — returned to an authenticated ledger:read caller with a 200 and no
// error. A zero balance is indistinguishable from a real answer, which makes it
// worse than an endpoint that fails.
//
// Its other three parameters were no better: include_trc10 and
// include_resources satisfy the handler's "at least one include" gate and are
// then never read, so they returned 200 with an empty body. Only include_trx
// ever did anything.
//
// The chain-neutral GET /api/v1/balances is the v1 balance path: it reads
// project_asset_postings, which canonical ingestion actually writes. This test
// fails if the route is remounted, and again if a policy is added back for one —
// an /api/v1 route with no policy fails closed with a 500, which would read like
// an ordinary bug rather than the return of a silently-wrong money answer.
func TestTronBalanceRouteIsUnmountedAndUnclassified(t *testing.T) {
	if _, classified := requiredScopes(http.MethodGet, "/api/v1/tron/{address}/balance"); classified {
		t.Error("legacy Tron balance route still has an authorization policy")
	}

	digest := sha256.Sum256([]byte("tron-balance-containment-secret"))
	keysJSON := fmt.Sprintf(`[{"id":"tron-balance-containment","project_id":"00000000-0000-0000-0000-000000000001","sha256":"%s","scopes":["ledger:read"]}]`, hex.EncodeToString(digest[:]))
	a := &app.App{
		Config: &config.Config{
			Mode:    config.ModeTestnet,
			APIAuth: config.APIAuthConfig{KeysJSON: keysJSON},
		},
		Chains: []appchains.Chain{allRouteFixtureChain{}},
	}
	router := newRouter(a, mainnetPublicRouteFixture{})

	// Concrete request paths, not the mux template above: this asserts nothing
	// answers the URL a merchant would actually call, with and without the
	// TRC-20 selector that produced the wrong number.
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

	// Positive half, so this test is self-contained rather than leaning on a
	// sibling to prove the fixture mounts anything at all: a surviving Tron
	// route in the same router and under the same key must NOT 404. Without
	// this, a registrar that mounted nothing — or a broken fixture — would
	// satisfy every assertion above.
	surviving := httptest.NewRequest(http.MethodGet, "/api/v1/tron/tokens", nil)
	surviving.Header.Set("Authorization", "Bearer tron-balance-containment-secret")
	survivingResponse := httptest.NewRecorder()
	router.ServeHTTP(survivingResponse, surviving)
	if survivingResponse.Code == http.StatusNotFound {
		t.Fatalf("GET /api/v1/tron/tokens 404s, so the 404s above prove nothing about this route")
	}
}

type mainnetPublicRouteFixture struct{}

func (mainnetPublicRouteFixture) Register(router *routes.Router) {
	router.HandleFunc("GET /api/v1/networks", func(response http.ResponseWriter, _ *http.Request) {
		response.WriteHeader(http.StatusNoContent)
	})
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
func (allRouteFixtureChain) RegisterRoutes(router *routes.Router) {
	bitcoinroutes.NewHandler(nil, nil, models.BitcoinNetwork("")).Register(router)
	ethereumroutes.NewHandler(nil, nil, nil).Register(router)
	tronroutes.NewHandler(nil, nil, models.TronNetwork(""), nil).Register(router)
	solanaroutes.NewHandler(nil, nil, models.SolanaNetwork("")).Register(router)
	xrplroutes.NewHandler(nil, nil, models.XRPLNetwork("")).Register(router)
}

var _ appchains.Chain = allRouteFixtureChain{}
var _ appchains.RouteProvider = allRouteFixtureChain{}
