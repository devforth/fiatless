package server

import (
	"fmt"
	"net/http"
	"strings"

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

// Exhaustive: a registered /api/v1 route without an entry fails closed.
var apiRoutePolicyDefinitions = []routePolicyDefinition{
	{http.MethodGet, "/api/v1/networks", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/assets", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/rates", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	// A configuration change: admin scope, not the read scope of its GET.
	{http.MethodPost, "/api/v1/rates/sources", []apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodPost, "/api/v1/wallets", []apiauth.Scope{apiauth.ScopeWalletsWrite}},
	{http.MethodGet, "/api/v1/wallets", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/wallets/{id}", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/balances", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/transactions", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/transactions/{id}", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	// Operator read across treasury and projects: never the merchant read scope.
	{http.MethodGet, "/api/v1/transactions/{id}/bitcoin-flow", []apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodPost, "/api/v1/withdrawals", []apiauth.Scope{apiauth.ScopeWithdrawalsWrite}},
	{http.MethodGet, "/api/v1/withdrawals/{id}", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodPost, "/api/v1/webhook-endpoints", []apiauth.Scope{apiauth.ScopeWebhooksManage}},
	{http.MethodGet, "/api/v1/webhook-endpoints", []apiauth.Scope{apiauth.ScopeWebhooksManage}},
	{http.MethodPost, "/api/v1/webhook-endpoints/{id}/disable", []apiauth.Scope{apiauth.ScopeWebhooksManage}},
	{http.MethodPost, "/api/v1/webhook-endpoints/{id}/rotate-secret", []apiauth.Scope{apiauth.ScopeWebhooksManage}},
	// Delivery evidence exposes endpoint identity: the manage scope, not a read scope.
	{http.MethodGet, "/api/v1/webhook-deliveries", []apiauth.Scope{apiauth.ScopeWebhooksManage}},
	{http.MethodPost, "/api/v1/webhook-deliveries/{id}/replay", []apiauth.Scope{apiauth.ScopeWebhooksManage}},
	// Counts reveal business volume: authenticated, with its own read-only scope.
	{http.MethodGet, "/api/v1/metrics", []apiauth.Scope{apiauth.ScopeAdminMetrics}},

	{http.MethodGet, "/api/v1/blockchains/evm/available", []apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodPost, "/api/v1/blockchains", []apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodPost, "/api/v1/blockchains/{id}/confirmation-policy",
		[]apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodGet, "/api/v1/blockchains/{blockchain_id}/tokens/describe", []apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodPost, "/api/v1/blockchains/{blockchain_id}/assets", []apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodPost, "/api/v1/blockchains/{blockchain_id}/assets/{chain_asset_id}/enable", []apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodGet, "/api/v1/coins", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodPost, "/api/v1/coins", []apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodGet, "/api/v1/coins/{coin_id}", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/coins/{coin_id}/tokens", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/coins/{coin_id}/resolve-token", []apiauth.Scope{apiauth.ScopeLedgerRead}},

	{http.MethodGet, "/api/v1/admin/treasury", []apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodPost, "/api/v1/treasury/counts", []apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodPost, "/api/v1/admin/withdrawals/{id}/fail-consumed-nonce", []apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodPost, "/api/v1/admin/withdrawals/{id}/fail", []apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodPost, "/api/v1/admin/deposit-gaps/{id}/credit", []apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodGet, "/api/v1/admin/transactions/{id}/unrequested-arrivals", []apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodPost, "/api/v1/admin/transactions/{id}/unrequested-arrivals", []apiauth.Scope{apiauth.ScopeAdminChains}},

	{http.MethodPost, "/api/v1/sweeps/sessions", []apiauth.Scope{apiauth.ScopeAdminSweep}},
	{http.MethodGet, "/api/v1/sweeps/sessions", []apiauth.Scope{apiauth.ScopeAdminSweep}},
	{http.MethodGet, "/api/v1/sweeps/assets", []apiauth.Scope{apiauth.ScopeAdminSweep}},
	{http.MethodPost, "/api/v1/sweeps/assets/{chain_asset_id}", []apiauth.Scope{apiauth.ScopeAdminSweep}},
	{http.MethodPost, "/api/v1/sweeps/networks/{network_id}", []apiauth.Scope{apiauth.ScopeAdminSweep}},
	{http.MethodGet, "/api/v1/sweeps/cases", []apiauth.Scope{apiauth.ScopeAdminSweep}},
}

var apiRoutePolicies = mustBuildRoutePolicies(apiRoutePolicyDefinitions)

// Routes on the structured public error contract; the rest keep their historical error body.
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

	{http.MethodPost, "/api/v1/webhook-endpoints"}:                          {},
	{http.MethodGet, "/api/v1/webhook-endpoints"}:                           {},
	{http.MethodPost, "/api/v1/webhook-endpoints/{id}/disable"}:             {},
	{http.MethodPost, "/api/v1/webhook-endpoints/{id}/rotate-secret"}:       {},
	{http.MethodGet, "/api/v1/webhook-deliveries"}:                          {},
	{http.MethodPost, "/api/v1/webhook-deliveries/{id}/replay"}:             {},
	{http.MethodGet, "/api/v1/metrics"}:                                     {},
	{http.MethodGet, "/api/v1/admin/treasury"}:                              {},
	{http.MethodPost, "/api/v1/treasury/counts"}:                            {},
	{http.MethodPost, "/api/v1/admin/withdrawals/{id}/fail-consumed-nonce"}: {},
	{http.MethodPost, "/api/v1/admin/withdrawals/{id}/fail"}:                {},
	{http.MethodPost, "/api/v1/admin/deposit-gaps/{id}/credit"}:             {},

	{http.MethodGet, "/api/v1/admin/transactions/{id}/unrequested-arrivals"}:  {},
	{http.MethodPost, "/api/v1/admin/transactions/{id}/unrequested-arrivals"}: {},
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

// r.Pattern is "METHOD /path/{var}"; the policy tables key on the path half.
func patternPath(r *http.Request) string {
	if _, path, ok := strings.Cut(r.Pattern, " "); ok {
		return path
	}
	return r.Pattern
}
