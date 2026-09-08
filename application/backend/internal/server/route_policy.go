package server

import (
	"fmt"
	"net/http"

	"fiatless/internal/apiauth"
)

type routePolicyKey struct {
	method string
	path   string
}

type routePolicyDefinition struct {
	method string
	path   string
	scopes []apiauth.Scope
}

// apiRoutePolicyDefinitions is exhaustive: authentication fails closed when a
// registered /api/v1 method/template has no entry, so a route and its policy
// are one reviewed change.
var apiRoutePolicyDefinitions = []routePolicyDefinition{
	{http.MethodGet, "/api/v1/networks", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/assets", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/rates", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	// Suspending or restoring a rate source is a console-driven configuration
	// change, so it carries the same scope as the other one — POST
	// /api/v1/blockchains — and not the read scope its own GET uses.
	{http.MethodPost, "/api/v1/rates/sources", []apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodPost, "/api/v1/wallets", []apiauth.Scope{apiauth.ScopeWalletsWrite}},
	{http.MethodGet, "/api/v1/wallets", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/wallets/{id}", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/balances", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/transactions", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/transactions/{id}", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodPost, "/api/v1/withdrawals", []apiauth.Scope{apiauth.ScopeWithdrawalsWrite}},
	{http.MethodGet, "/api/v1/withdrawals/{id}", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodPost, "/api/v1/webhook-endpoints", []apiauth.Scope{apiauth.ScopeWebhooksManage}},
	{http.MethodGet, "/api/v1/webhook-endpoints", []apiauth.Scope{apiauth.ScopeWebhooksManage}},
	{http.MethodPost, "/api/v1/webhook-endpoints/{id}/disable", []apiauth.Scope{apiauth.ScopeWebhooksManage}},
	{http.MethodPost, "/api/v1/webhook-endpoints/{id}/rotate-secret", []apiauth.Scope{apiauth.ScopeWebhooksManage}},
	// Delivery evidence carries event types and endpoint identity, so it is
	// gated by the same scope that manages the destinations themselves.
	{http.MethodGet, "/api/v1/webhook-deliveries", []apiauth.Scope{apiauth.ScopeWebhooksManage}},
	{http.MethodPost, "/api/v1/webhook-deliveries/{id}/replay", []apiauth.Scope{apiauth.ScopeWebhooksManage}},
	// Operational counts reveal business volume, so the scrape credential is
	// authenticated like any other and carries only this one read-only scope.
	{http.MethodGet, "/api/v1/metrics", []apiauth.Scope{apiauth.ScopeAdminMetrics}},

	{http.MethodGet, "/api/v1/blockchains/evm/available", []apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodPost, "/api/v1/blockchains", []apiauth.Scope{apiauth.ScopeAdminChains}},
	// Token listing decides what this deployment accepts and pays out; it is
	// the chain-administration scope, like creating a coin or a network.
	{http.MethodGet, "/api/v1/blockchains/{blockchain_id}/tokens/describe", []apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodPost, "/api/v1/blockchains/{blockchain_id}/assets", []apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodPost, "/api/v1/blockchains/{blockchain_id}/assets/{chain_asset_id}/enable", []apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodGet, "/api/v1/tokens", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/tokens/{token_id}", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/coins", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodPost, "/api/v1/coins", []apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodGet, "/api/v1/coins/{coin_id}", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/coins/{coin_id}/tokens", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/coins/{coin_id}/resolve-token", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/chains", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/chains/{chain_id}", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/chains/{chain_id}/networks", []apiauth.Scope{apiauth.ScopeLedgerRead}},

	// The sweep control plane moves treasury money by opening a lane's session
	// early, so it carries the sweep scope the treasury-address reads use.
	{http.MethodPost, "/api/v1/sweeps/sessions", []apiauth.Scope{apiauth.ScopeAdminSweep}},
	{http.MethodGet, "/api/v1/sweeps/sessions", []apiauth.Scope{apiauth.ScopeAdminSweep}},
	{http.MethodGet, "/api/v1/sweeps/assets", []apiauth.Scope{apiauth.ScopeAdminSweep}},
	{http.MethodPost, "/api/v1/sweeps/assets/{chain_asset_id}", []apiauth.Scope{apiauth.ScopeAdminSweep}},

	{http.MethodGet, "/api/v1/bitcoin/{address}/balance", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/bitcoin/tokens", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/bitcoin/main-wallet/address", []apiauth.Scope{apiauth.ScopeAdminSweep}},
	{http.MethodPost, "/api/v1/bitcoin/validate-address", []apiauth.Scope{apiauth.ScopeLedgerRead}},

	{http.MethodGet, "/api/v1/ethereum/{chain_id}/{address}/balance", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/ethereum/{chain_id}/tokens", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/ethereum/{chain_id}/main-wallet/address", []apiauth.Scope{apiauth.ScopeAdminSweep}},
	{http.MethodPost, "/api/v1/ethereum/{chain_id}/validate-address", []apiauth.Scope{apiauth.ScopeLedgerRead}},

	{http.MethodGet, "/api/v1/tron/main-wallet/address", []apiauth.Scope{apiauth.ScopeAdminSweep}},
	{http.MethodGet, "/api/v1/tron/tokens", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodPost, "/api/v1/tron/validate-address", []apiauth.Scope{apiauth.ScopeLedgerRead}},

	{http.MethodGet, "/api/v1/solana/{address}/balance", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/solana/tokens", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/solana/main-wallet/address", []apiauth.Scope{apiauth.ScopeAdminSweep}},
	{http.MethodPost, "/api/v1/solana/validate-address", []apiauth.Scope{apiauth.ScopeLedgerRead}},

	{http.MethodGet, "/api/v1/xrpl/{address}/balance", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/xrpl/tokens", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/xrpl/main-wallet/address", []apiauth.Scope{apiauth.ScopeAdminSweep}},
	{http.MethodPost, "/api/v1/xrpl/validate-address", []apiauth.Scope{apiauth.ScopeLedgerRead}},
}

var apiRoutePolicies = mustBuildRoutePolicies(apiRoutePolicyDefinitions)

// publicErrorContractRoutes is separate from the scope map: legacy routes keep
// their historical error body, the chain-neutral contract is structured.
var publicErrorContractRoutes = map[routePolicyKey]struct{}{
	{http.MethodGet, "/api/v1/networks"}:          {},
	{http.MethodGet, "/api/v1/assets"}:            {},
	{http.MethodGet, "/api/v1/rates"}:             {},
	{http.MethodPost, "/api/v1/rates/sources"}:    {},
	{http.MethodPost, "/api/v1/wallets"}:          {},
	{http.MethodGet, "/api/v1/wallets"}:           {},
	{http.MethodGet, "/api/v1/wallets/{id}"}:      {},
	{http.MethodGet, "/api/v1/balances"}:          {},
	{http.MethodGet, "/api/v1/transactions"}:      {},
	{http.MethodGet, "/api/v1/transactions/{id}"}: {},
	{http.MethodPost, "/api/v1/withdrawals"}:      {},
	{http.MethodGet, "/api/v1/withdrawals/{id}"}:  {},

	{http.MethodPost, "/api/v1/webhook-endpoints"}:                    {},
	{http.MethodGet, "/api/v1/webhook-endpoints"}:                     {},
	{http.MethodPost, "/api/v1/webhook-endpoints/{id}/disable"}:       {},
	{http.MethodPost, "/api/v1/webhook-endpoints/{id}/rotate-secret"}: {},
	{http.MethodGet, "/api/v1/webhook-deliveries"}:                    {},
	{http.MethodPost, "/api/v1/webhook-deliveries/{id}/replay"}:       {},
}

func mustBuildRoutePolicies(definitions []routePolicyDefinition) map[routePolicyKey][]apiauth.Scope {
	policies := make(map[routePolicyKey][]apiauth.Scope, len(definitions))
	for _, definition := range definitions {
		key := routePolicyKey{method: definition.method, path: definition.path}
		if _, duplicate := policies[key]; duplicate {
			panic(fmt.Sprintf("duplicate API route policy for %s %s", key.method, key.path))
		}
		if len(definition.scopes) == 0 {
			panic(fmt.Sprintf("API route policy has no scopes for %s %s", key.method, key.path))
		}
		policies[key] = append([]apiauth.Scope(nil), definition.scopes...)
	}
	return policies
}

func requiredScopes(method, pathTemplate string) ([]apiauth.Scope, bool) {
	scopes, ok := apiRoutePolicies[routePolicyKey{method: method, path: pathTemplate}]
	return scopes, ok
}

func usesPublicErrorContract(method, pathTemplate string) bool {
	_, ok := publicErrorContractRoutes[routePolicyKey{method: method, path: pathTemplate}]
	return ok
}
