package server

import (
	"fmt"
	"net/http"

	"github.com/devforth/fiatless/application/backend/internal/apiauth"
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

// anyKey admits every valid key and needs no scope: GET /api/v1/key alone, which says what the calling key holds.
var anyKey = []apiauth.Scope{}

// Exhaustive: a registered /api/v1 route without an entry fails closed.
var apiRoutePolicyDefinitions = []routePolicyDefinition{
	{http.MethodGet, "/api/v1/key", anyKey},
	{http.MethodGet, "/api/v1/networks", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/assets", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/rates", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodPost, "/api/v1/wallets", []apiauth.Scope{apiauth.ScopeWalletsWrite}},
	{http.MethodGet, "/api/v1/wallets", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/wallets/{id}", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/balances", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/transactions", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/transactions/{id}", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	// Operator read across treasury and ledger: never the merchant read scope.
	{http.MethodGet, "/api/v1/transactions/{id}/bitcoin-flow", []apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodPost, "/api/v1/held-payments/{id}/decision", []apiauth.Scope{apiauth.ScopePayoutsWrite}},
	{http.MethodPost, "/api/v1/payouts", []apiauth.Scope{apiauth.ScopePayoutsWrite}},
	{http.MethodGet, "/api/v1/payouts", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodGet, "/api/v1/payouts/{id}", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodPost, "/api/v1/webhook-endpoints", []apiauth.Scope{apiauth.ScopeWebhooksManage}},
	{http.MethodGet, "/api/v1/webhook-endpoints", []apiauth.Scope{apiauth.ScopeWebhooksManage}},
	{http.MethodPost, "/api/v1/webhook-endpoints/{id}", []apiauth.Scope{apiauth.ScopeWebhooksManage}},
	{http.MethodPost, "/api/v1/webhook-endpoints/{id}/disable", []apiauth.Scope{apiauth.ScopeWebhooksManage}},
	{http.MethodPost, "/api/v1/webhook-endpoints/{id}/rotate-secret", []apiauth.Scope{apiauth.ScopeWebhooksManage}},
	{http.MethodPost, "/api/v1/webhook-endpoints/{id}/test", []apiauth.Scope{apiauth.ScopeWebhooksManage}},
	// Delivery evidence exposes endpoint identity and event bodies: the manage scope, not a read scope.
	{http.MethodGet, "/api/v1/webhook-deliveries", []apiauth.Scope{apiauth.ScopeWebhooksManage}},
	{http.MethodGet, "/api/v1/webhook-deliveries/{id}", []apiauth.Scope{apiauth.ScopeWebhooksManage}},
	{http.MethodPost, "/api/v1/webhook-deliveries/{id}/replay", []apiauth.Scope{apiauth.ScopeWebhooksManage}},
	// Counts reveal business volume: authenticated, with its own read-only scope.
	{http.MethodGet, "/api/v1/admin/metrics", []apiauth.Scope{apiauth.ScopeAdminMetrics}},
	// The sources behind each price name operators' reasons and keys: the operator's, never the read scope of GET /rates.
	{http.MethodGet, "/api/v1/admin/rates/sources", []apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodPost, "/api/v1/admin/rates/sources", []apiauth.Scope{apiauth.ScopeAdminChains}},

	{http.MethodPost, "/api/v1/networks/{network_id}/confirmation-policy",
		[]apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodPost, "/api/v1/networks/{network_id}/fee-policy", []apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodGet, "/api/v1/networks/{network_id}/assets/describe", []apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodPost, "/api/v1/networks/{network_id}/assets", []apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodPost, "/api/v1/networks/{network_id}/assets/{asset_id}/enable", []apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodGet, "/api/v1/coins", []apiauth.Scope{apiauth.ScopeLedgerRead}},
	{http.MethodPost, "/api/v1/coins", []apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodPost, "/api/v1/coins/{id}/rate-sources", []apiauth.Scope{apiauth.ScopeAdminChains}},

	{http.MethodGet, "/api/v1/admin/treasury", []apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodGet, "/api/v1/admin/payouts/fee-estimate", []apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodPost, "/api/v1/admin/treasury/counts", []apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodPost, "/api/v1/admin/payouts/{id}/paid-by", []apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodPost, "/api/v1/admin/payouts/{id}/fail", []apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodPost, "/api/v1/admin/payouts/{id}/fill-nonce-gap", []apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodPost, "/api/v1/admin/payouts/{id}/release", []apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodGet, "/api/v1/admin/payout-sends", []apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodPost, "/api/v1/admin/payout-sends", []apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodPost, "/api/v1/admin/networks/{network_id}/clear-halt", []apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodPost, "/api/v1/admin/networks/{network_id}/skip-unreadable", []apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodPost, "/api/v1/admin/networks/{network_id}/deposit-index", []apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodPost, "/api/v1/admin/wallets/{id}/resume-history", []apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodPost, "/api/v1/admin/assets/{asset_id}/capability", []apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodGet, "/api/v1/admin/payout-approval", []apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodPost, "/api/v1/admin/payout-approval", []apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodPost, "/api/v1/admin/payouts/{id}/approve", []apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodPost, "/api/v1/admin/payouts/{id}/reject", []apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodPost, "/api/v1/admin/held-payments/{id}/decision", []apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodPost, "/api/v1/admin/deposit-gaps/{id}/credit", []apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodPost, "/api/v1/admin/deposit-gaps/{id}/reverse-credit", []apiauth.Scope{apiauth.ScopeAdminChains}},
	// An operator scope: under webhooks:manage a merchant key could aim the api at the install's own network.
	{http.MethodGet, "/api/v1/admin/webhooks/private-addresses", []apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodPost, "/api/v1/admin/webhooks/private-addresses", []apiauth.Scope{apiauth.ScopeAdminChains}},
	// Custody: the console's operator key, never a merchant's.
	{http.MethodGet, "/api/v1/admin/treasury-bindings", []apiauth.Scope{apiauth.ScopeAdminChains}},
	{http.MethodPost, "/api/v1/admin/treasury-bindings/{id}/start-over", []apiauth.Scope{apiauth.ScopeAdminChains}},

	{http.MethodPost, "/api/v1/sweeps/sessions", []apiauth.Scope{apiauth.ScopeAdminSweep}},
	{http.MethodGet, "/api/v1/sweeps", []apiauth.Scope{apiauth.ScopeAdminSweep}},
	{http.MethodGet, "/api/v1/sweeps/assets", []apiauth.Scope{apiauth.ScopeAdminSweep}},
	{http.MethodPost, "/api/v1/sweeps/assets/{asset_id}", []apiauth.Scope{apiauth.ScopeAdminSweep}},
	{http.MethodPost, "/api/v1/sweeps/networks/{network_id}", []apiauth.Scope{apiauth.ScopeAdminSweep}},
}

var apiRoutePolicies = mustBuildRoutePolicies(apiRoutePolicyDefinitions)

// The only patterns served with no key, matched exactly: any other route without a policy fails closed, wherever mounted.
var publicRoutePatterns = map[string]bool{"GET /livez": true, "GET /readyz": true, "GET /static/": true}

func mustBuildRoutePolicies(definitions []routePolicyDefinition) map[routePolicyKey][]apiauth.Scope {
	policies := make(map[routePolicyKey][]apiauth.Scope, len(definitions))
	for _, definition := range definitions {
		key := routePolicyKey{method: definition.method, path: definition.path}
		if _, duplicate := policies[key]; duplicate {
			panic(fmt.Sprintf("duplicate API route policy for %s %s", key.method, key.path))
		}
		if definition.scopes == nil {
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
