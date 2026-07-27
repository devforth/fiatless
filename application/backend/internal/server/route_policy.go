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

// apiRoutePolicyDefinitions is deliberately exhaustive. Authentication fails
// closed when a registered /api/v1 method/template has no entry, making route
// addition and authorization policy one reviewed change rather than relying on
// path-prefix or handler-name heuristics.
var apiRoutePolicyDefinitions = []routePolicyDefinition{
	{http.MethodGet, "/api/v1/networks", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/assets", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodPost, "/api/v1/wallets", []apiauth.Scope{apiauth.ScopeWalletsWrite}},
	{http.MethodGet, "/api/v1/wallets", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/wallets/{id}", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/wallets/{id}/balances", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/transactions", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/transactions/{id}", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodPost, "/api/v1/withdrawals", []apiauth.Scope{apiauth.ScopeWithdrawalsWrite}},
	{http.MethodGet, "/api/v1/withdrawals/{id}", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodPost, "/api/v1/webhook-endpoints", []apiauth.Scope{apiauth.ScopeWebhooksManage}},
	{http.MethodGet, "/api/v1/webhook-endpoints", []apiauth.Scope{apiauth.ScopeWebhooksManage}},
	{http.MethodPost, "/api/v1/webhook-endpoints/{id}/disable", []apiauth.Scope{apiauth.ScopeWebhooksManage}},
	{http.MethodPost, "/api/v1/webhook-endpoints/{id}/rotate-secret", []apiauth.Scope{apiauth.ScopeWebhooksManage}},
	// Operational counts reveal business volume, so the scrape credential is
	// authenticated like any other and carries only this one read-only scope.
	{http.MethodGet, "/api/v1/metrics", []apiauth.Scope{apiauth.ScopeAdminMetrics}},

	{http.MethodGet, "/api/v1/blockchains/evm/available", []apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodPost, "/api/v1/blockchains", []apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodGet, "/api/v1/tokens", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/tokens/{token_id}", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/coins", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/coins/{coin_id}", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/coins/{coin_id}/tokens", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/coins/{coin_id}/resolve-token", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/chains", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/chains/{chain_id}", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/chains/{chain_id}/networks", []apiauth.Scope{apiauth.ScopeLedgerRead}},

	{http.MethodGet, "/api/v1/bitcoin/{address}/balance", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodPost, "/api/v1/bitcoin/create-wallet", []apiauth.Scope{apiauth.ScopeWalletsWrite}},
	{http.MethodPost, "/api/v1/bitcoin/withdraw", []apiauth.Scope{apiauth.ScopeWithdrawalsWrite}},
	{http.MethodGet, "/api/v1/bitcoin/tokens", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/bitcoin/main-wallet/address", []apiauth.Scope{apiauth.ScopeAdminSweep}},
	{http.MethodPost, "/api/v1/bitcoin/validate-address", []apiauth.Scope{apiauth.ScopeLedgerRead}},

	{http.MethodPost, "/api/v1/ethereum/{chain_id}/create-wallet", []apiauth.Scope{apiauth.ScopeWalletsWrite}},
	{http.MethodGet, "/api/v1/ethereum/{chain_id}/{address}/balance", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodPost, "/api/v1/ethereum/{chain_id}/withdraw", []apiauth.Scope{apiauth.ScopeWithdrawalsWrite}},
	{http.MethodGet, "/api/v1/ethereum/{chain_id}/tokens", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/ethereum/{chain_id}/main-wallet/address", []apiauth.Scope{apiauth.ScopeAdminSweep}},
	{http.MethodPost, "/api/v1/ethereum/{chain_id}/validate-address", []apiauth.Scope{apiauth.ScopeLedgerRead}},

	{http.MethodPost, "/api/v1/tron/create-wallet", []apiauth.Scope{apiauth.ScopeWalletsWrite}},
	{http.MethodGet, "/api/v1/tron/{address}/balance", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodPost, "/api/v1/tron/withdraw", []apiauth.Scope{apiauth.ScopeWithdrawalsWrite}},
	{http.MethodGet, "/api/v1/tron/main-wallet/address", []apiauth.Scope{apiauth.ScopeAdminSweep}},
	{http.MethodGet, "/api/v1/tron/tokens", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodPost, "/api/v1/tron/validate-address", []apiauth.Scope{apiauth.ScopeLedgerRead}},

	{http.MethodPost, "/api/v1/solana/create-wallet", []apiauth.Scope{apiauth.ScopeWalletsWrite}},
	{http.MethodGet, "/api/v1/solana/{address}/balance", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodPost, "/api/v1/solana/withdraw", []apiauth.Scope{apiauth.ScopeWithdrawalsWrite}},
	{http.MethodGet, "/api/v1/solana/tokens", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/solana/main-wallet/address", []apiauth.Scope{apiauth.ScopeAdminSweep}},
	{http.MethodPost, "/api/v1/solana/validate-address", []apiauth.Scope{apiauth.ScopeLedgerRead}},

	{http.MethodGet, "/api/v1/xrpl/{address}/balance", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodPost, "/api/v1/xrpl/create-wallet", []apiauth.Scope{apiauth.ScopeWalletsWrite}},
	{http.MethodPost, "/api/v1/xrpl/withdraw", []apiauth.Scope{apiauth.ScopeWithdrawalsWrite}},
	{http.MethodGet, "/api/v1/xrpl/tokens", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/xrpl/main-wallet/address", []apiauth.Scope{apiauth.ScopeAdminSweep}},
	{http.MethodPost, "/api/v1/xrpl/validate-address", []apiauth.Scope{apiauth.ScopeLedgerRead}},
}

var apiRoutePolicies = mustBuildRoutePolicies(apiRoutePolicyDefinitions)

// publicErrorContractRoutes is intentionally separate from the authorization
// scope map: legacy routes retain their historical error body during the v1
// migration, while the chain-neutral contract is structured from day one.
var publicErrorContractRoutes = map[routePolicyKey]struct{}{
	{http.MethodGet, "/api/v1/networks"}:              {},
	{http.MethodGet, "/api/v1/assets"}:                {},
	{http.MethodPost, "/api/v1/wallets"}:              {},
	{http.MethodGet, "/api/v1/wallets"}:               {},
	{http.MethodGet, "/api/v1/wallets/{id}"}:          {},
	{http.MethodGet, "/api/v1/wallets/{id}/balances"}: {},
	{http.MethodGet, "/api/v1/transactions"}:          {},
	{http.MethodGet, "/api/v1/transactions/{id}"}:     {},
	{http.MethodPost, "/api/v1/withdrawals"}:          {},
	{http.MethodGet, "/api/v1/withdrawals/{id}"}:      {},

	{http.MethodPost, "/api/v1/webhook-endpoints"}:                    {},
	{http.MethodGet, "/api/v1/webhook-endpoints"}:                     {},
	{http.MethodPost, "/api/v1/webhook-endpoints/{id}/disable"}:       {},
	{http.MethodPost, "/api/v1/webhook-endpoints/{id}/rotate-secret"}: {},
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
