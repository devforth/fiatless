package server

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/app"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/routes/publicapi"
)

// A key that signs: no network runs without one.
var testWebhookConfig = config.WebhookConfig{SigningKey: strings.Repeat("A", 43)}

func TestRouteTable(t *testing.T) {
	const allScopes, readOnly, hooksOnly = "all-scopes-secret", "read-only-secret", "webhooks-manage-secret"
	allDigest := sha256.Sum256([]byte(allScopes))
	readDigest := sha256.Sum256([]byte(readOnly))
	hooksDigest := sha256.Sum256([]byte(hooksOnly))
	keysJSON := fmt.Sprintf(`[
		{"id":"all","sha256":%q,"scopes":["ledger:read","wallets:write","payouts:write","webhooks:manage","admin:metrics","admin:chains","admin:sweep"]},
		{"id":"ro","sha256":%q,"scopes":["ledger:read"]},
		{"id":"hooks","sha256":%q,"scopes":["webhooks:manage"]}]`,
		hex.EncodeToString(allDigest[:]), hex.EncodeToString(readDigest[:]), hex.EncodeToString(hooksDigest[:]))
	a := &app.App{
		Config: &config.Config{APIAuth: config.APIAuthConfig{KeysJSON: keysJSON}},
	}
	router := newRouter(a, publicapi.NewHandler(nil, testWebhookConfig))
	registerHealthRoutes(router, nil)

	const requestID = "route-table"
	const id = "0f9e8d7c-6b5a-4f3e-8d1c-2b3a4c5d6e7f"
	// One envelope on every route, the operator doors' included.
	envelope := func(code, message string) string {
		return `{"error":{"code":"` + code + `","message":"` + message + `"},"request_id":"route-table"}`
	}
	public401 := envelope("authentication_required", "authentication required")
	public403 := envelope("permission_denied", "permission denied")
	internal := envelope("internal_error", "internal error")
	invalid := func(message string) string { return envelope("invalid_request", message) }
	invalidID := `{"error":{"code":"invalid_request","message":"invalid request field: id","field":"id"},"request_id":"route-table"}`

	type row struct {
		method, path string
		secret, body string // an empty secret sends no Authorization header
		status       int
		want         string // exact body; "" leaves the body unpinned
		echoesID     bool   // X-Request-ID comes back: the middleware ran
		json         bool   // sent as application/json
	}
	unauthenticated := []row{
		{method: "GET", path: "/api/v1/key", status: 401, want: public401},
		{method: "GET", path: "/api/v1/networks", status: 401, want: public401},
		{method: "GET", path: "/api/v1/assets", status: 401, want: public401},
		{method: "GET", path: "/api/v1/rates", status: 401, want: public401},
		{method: "POST", path: "/api/v1/wallets", status: 401, want: public401},
		{method: "GET", path: "/api/v1/wallets", status: 401, want: public401},
		{method: "GET", path: "/api/v1/wallets/" + id, status: 401, want: public401},
		{method: "GET", path: "/api/v1/balances", status: 401, want: public401},
		{method: "GET", path: "/api/v1/transactions", status: 401, want: public401},
		{method: "GET", path: "/api/v1/transactions/" + id, status: 401, want: public401},
		{method: "GET", path: "/api/v1/transactions/" + id + "/bitcoin-flow", status: 401, want: public401},
		{method: "POST", path: "/api/v1/payouts", status: 401, want: public401},
		{method: "GET", path: "/api/v1/payouts", status: 401, want: public401},
		{method: "GET", path: "/api/v1/payouts/" + id, status: 401, want: public401},
		{method: "POST", path: "/api/v1/webhook-endpoints", status: 401, want: public401},
		{method: "GET", path: "/api/v1/webhook-endpoints", status: 401, want: public401},
		{method: "POST", path: "/api/v1/webhook-endpoints/" + id, status: 401, want: public401},
		{method: "POST", path: "/api/v1/webhook-endpoints/" + id + "/disable", status: 401, want: public401},
		{method: "POST", path: "/api/v1/webhook-endpoints/" + id + "/rotate-secret", status: 401, want: public401},
		{method: "POST", path: "/api/v1/webhook-endpoints/" + id + "/test", status: 401, want: public401},
		{method: "GET", path: "/api/v1/webhook-deliveries", status: 401, want: public401},
		{method: "GET", path: "/api/v1/webhook-deliveries/" + id, status: 401, want: public401},
		{method: "POST", path: "/api/v1/webhook-deliveries/" + id + "/replay", status: 401, want: public401},

		{method: "GET", path: "/api/v1/admin/metrics", status: 401, want: public401},
		{method: "GET", path: "/api/v1/admin/rates/sources", status: 401, want: public401},
		{method: "POST", path: "/api/v1/admin/rates/sources", status: 401, want: public401},
		{method: "GET", path: "/api/v1/admin/treasury", status: 401, want: public401},
		{method: "GET", path: "/api/v1/admin/payouts/fee-estimate", status: 401, want: public401},
		{method: "POST", path: "/api/v1/admin/treasury/counts", status: 401, want: public401},
		{method: "POST", path: "/api/v1/admin/payouts/" + id + "/fail-consumed-nonce", status: 401, want: public401},
		{method: "POST", path: "/api/v1/admin/payouts/" + id + "/fail", status: 401, want: public401},
		{method: "GET", path: "/api/v1/admin/payout-approval", status: 401, want: public401},
		{method: "POST", path: "/api/v1/admin/payout-approval", status: 401, want: public401},
		{method: "POST", path: "/api/v1/admin/payouts/" + id + "/approve", status: 401, want: public401},
		{method: "POST", path: "/api/v1/admin/payouts/" + id + "/reject", status: 401, want: public401},
		{method: "POST", path: "/api/v1/admin/deposit-gaps/" + id + "/credit", status: 401, want: public401},
		{method: "GET", path: "/api/v1/admin/transactions/" + id + "/unrequested-arrivals", status: 401, want: public401},
		{method: "POST", path: "/api/v1/admin/transactions/" + id + "/unrequested-arrivals", status: 401, want: public401},
		{method: "GET", path: "/api/v1/admin/webhooks/private-addresses", status: 401, want: public401},
		{method: "POST", path: "/api/v1/admin/webhooks/private-addresses", status: 401, want: public401},
		{method: "GET", path: "/api/v1/admin/treasury-bindings", status: 401, want: public401},
		{method: "POST", path: "/api/v1/admin/treasury-bindings/" + id + "/start-over", status: 401, want: public401},
		{method: "POST", path: "/api/v1/admin/networks/" + id + "/clear-halt", status: 401, want: public401},
		{method: "POST", path: "/api/v1/admin/cases/" + id + "/resolve", status: 401, want: public401},
		{method: "POST", path: "/api/v1/admin/assets/" + id + "/capability", status: 401, want: public401},
		{method: "GET", path: "/api/v1/admin/payout-sends", status: 401, want: public401},
		{method: "POST", path: "/api/v1/admin/payout-sends", status: 401, want: public401},
		{method: "POST", path: "/api/v1/admin/payouts/" + id + "/release", status: 401, want: public401},
		{method: "GET", path: "/api/v1/networks/evm/available", status: 401, want: public401},
		{method: "POST", path: "/api/v1/networks", status: 401, want: public401},
		{method: "GET", path: "/api/v1/networks/" + id + "/assets/describe?contract=x", status: 401, want: public401},
		{method: "POST", path: "/api/v1/networks/" + id + "/assets", status: 401, want: public401},
		{method: "POST", path: "/api/v1/networks/" + id + "/assets/" + id + "/enable", status: 401, want: public401},
		{method: "POST", path: "/api/v1/networks/" + id + "/confirmation-policy", status: 401, want: public401},
		{method: "POST", path: "/api/v1/networks/" + id + "/fee-policy", status: 401, want: public401},
		{method: "GET", path: "/api/v1/coins", status: 401, want: public401},
		{method: "POST", path: "/api/v1/coins", status: 401, want: public401},
		{method: "POST", path: "/api/v1/coins/" + id + "/rate-sources", status: 401, want: public401},
		{method: "POST", path: "/api/v1/sweeps/sessions", status: 401, want: public401},
		{method: "GET", path: "/api/v1/sweeps", status: 401, want: public401},
		{method: "GET", path: "/api/v1/sweeps/assets", status: 401, want: public401},
		{method: "POST", path: "/api/v1/sweeps/assets/" + id, status: 401, want: public401},
		{method: "POST", path: "/api/v1/sweeps/networks/" + id, status: 401, want: public401},
	}
	if len(unauthenticated) != len(apiRoutePolicies) {
		t.Fatalf("table has %d unauthenticated rows, policy table has %d routes", len(unauthenticated), len(apiRoutePolicies))
	}
	for i := range unauthenticated {
		unauthenticated[i].echoesID = true
	}

	rows := append(unauthenticated, []row{
		{method: "GET", path: "/livez", status: 200, want: "ok\n", echoesID: true},
		{method: "GET", path: "/readyz", status: 503, echoesID: true},
		{method: "GET", path: "/static/missing.txt", status: 404, echoesID: true},
		{method: "GET", path: "/api/v1/does-not-exist", status: 404},
		{method: "GET", path: "/api/v1/coins/", status: 404},
		{method: "GET", path: "/api/v1/sweeps/cases", status: 404},
		{method: "HEAD", path: "/api/v1/networks", status: 405},
		{method: "HEAD", path: "/api/v1/coins", status: 405},
		{method: "HEAD", path: "/livez", status: 405},
		{method: "DELETE", path: "/livez", status: 405},

		{method: "GET", path: "/api/v1/coins", secret: "not-a-key", status: 401, want: public401, echoesID: true},
		{method: "GET", path: "/api/v1/admin/metrics", secret: readOnly, status: 403, want: public403, echoesID: true},
		// Any valid key reads its own scopes, one that may only manage webhooks too.
		{method: "GET", path: "/api/v1/key", secret: hooksOnly, status: 200, want: `{"id":"hooks","scopes":["webhooks:manage"]}`, echoesID: true},
		// Every operator door sits under /admin: the old paths answer nothing.
		{method: "GET", path: "/api/v1/metrics", secret: allScopes, status: 404},
		{method: "POST", path: "/api/v1/treasury/counts", secret: allScopes, status: 404},
		{method: "POST", path: "/api/v1/rates/sources", secret: allScopes, status: 404},
		// The network doors say network and asset: the blockchains and tokens paths answer nothing.
		{method: "GET", path: "/api/v1/blockchains", secret: allScopes, status: 404},
		{method: "POST", path: "/api/v1/blockchains", secret: allScopes, body: `{}`, status: 404},
		{method: "GET", path: "/api/v1/blockchains/evm/available", secret: allScopes, status: 404},
		{method: "POST", path: "/api/v1/blockchains/" + id + "/confirmation-policy", secret: allScopes, status: 404},
		{method: "POST", path: "/api/v1/blockchains/" + id + "/fee-policy", secret: allScopes, status: 404},
		{method: "GET", path: "/api/v1/blockchains/" + id + "/tokens/describe?contract=x", secret: allScopes, status: 404},
		{method: "GET", path: "/api/v1/networks/" + id + "/tokens/describe?contract=x", secret: allScopes, status: 404},
		{method: "POST", path: "/api/v1/blockchains/" + id + "/assets", secret: allScopes, body: `{}`, status: 404},
		{method: "POST", path: "/api/v1/blockchains/" + id + "/assets/" + id + "/enable", secret: allScopes, status: 404},
		{method: "GET", path: "/api/v1/transactions/" + id + "/bitcoin-flow", secret: readOnly, status: 403, want: public403, echoesID: true},
		{method: "POST", path: "/api/v1/wallets", secret: readOnly, status: 403, want: public403, echoesID: true},
		{method: "GET", path: "/api/v1/admin/treasury", secret: readOnly, status: 403, want: public403, echoesID: true},
		// A merchant's read key never prices the treasury's payouts.
		{method: "GET", path: "/api/v1/admin/payouts/fee-estimate", secret: readOnly, status: 403, want: public403, echoesID: true},
		{method: "POST", path: "/api/v1/admin/treasury/counts", secret: readOnly, status: 403, want: public403, echoesID: true},
		{method: "POST", path: "/api/v1/admin/treasury/counts", secret: allScopes, body: `{"asset_id":"` + id + `"}`, status: 415,
			want: `{"error":{"code":"unsupported_media_type","message":"Content-Type must be application/json"},"request_id":"route-table"}`, echoesID: true},
		{method: "POST", path: "/api/v1/admin/payouts/" + id + "/fail-consumed-nonce", secret: readOnly, status: 403, want: public403, echoesID: true},
		{method: "POST", path: "/api/v1/admin/payouts/not-a-uuid/fail-consumed-nonce", secret: allScopes, status: 400,
			want: invalidID, echoesID: true},
		{method: "POST", path: "/api/v1/admin/payouts/" + id + "/fail", secret: readOnly, status: 403, want: public403, echoesID: true},
		{method: "POST", path: "/api/v1/admin/payouts/not-a-uuid/fail", secret: allScopes, status: 400,
			want: invalidID, echoesID: true},
		// Approving a payout, or changing what the install holds for approval, is the operator's alone.
		{method: "GET", path: "/api/v1/admin/payout-approval", secret: readOnly, status: 403, want: public403, echoesID: true},
		{method: "POST", path: "/api/v1/admin/payout-approval", secret: hooksOnly, status: 403, want: public403, echoesID: true},
		{method: "POST", path: "/api/v1/admin/payouts/" + id + "/approve", secret: readOnly, status: 403, want: public403, echoesID: true},
		{method: "POST", path: "/api/v1/admin/payouts/" + id + "/reject", secret: readOnly, status: 403, want: public403, echoesID: true},
		{method: "POST", path: "/api/v1/admin/payouts/not-a-uuid/approve", secret: allScopes, status: 400,
			want: invalidID, echoesID: true},
		{method: "POST", path: "/api/v1/admin/payouts/not-a-uuid/reject", secret: allScopes, status: 400,
			want: invalidID, echoesID: true},
		{method: "GET", path: "/api/v1/admin/payout-approval", secret: allScopes, status: 500, want: internal, echoesID: true},
		{method: "POST", path: "/api/v1/admin/deposit-gaps/" + id + "/credit", secret: readOnly, status: 403, want: public403, echoesID: true},
		{method: "POST", path: "/api/v1/admin/deposit-gaps/not-a-uuid/credit", secret: allScopes, status: 400,
			want: invalidID, echoesID: true},
		{method: "GET", path: "/api/v1/admin/transactions/" + id + "/unrequested-arrivals", secret: readOnly, status: 403, want: public403, echoesID: true},
		{method: "POST", path: "/api/v1/admin/transactions/" + id + "/unrequested-arrivals", secret: readOnly, status: 403, want: public403, echoesID: true},
		{method: "GET", path: "/api/v1/admin/transactions/not-a-uuid/unrequested-arrivals", secret: allScopes, status: 400,
			want: invalidID, echoesID: true},
		// Opening private ranges is the operator's: a merchant's webhooks:manage key may not read or set it.
		{method: "GET", path: "/api/v1/admin/webhooks/private-addresses", secret: hooksOnly, status: 403, want: public403, echoesID: true},
		{method: "POST", path: "/api/v1/admin/webhooks/private-addresses", secret: hooksOnly,
			body: `{"block_private_addresses":false,"allowlist":["10.0.0.0/8"]}`, status: 403, want: public403, echoesID: true},
		{method: "POST", path: "/api/v1/admin/webhooks/private-addresses", secret: allScopes,
			body: `{"block_private_addresses":false,"allowlist":["10.0.0.0/8"]}`, status: 415,
			want: envelope("unsupported_media_type", "Content-Type must be application/json"), echoesID: true},
		{method: "GET", path: "/api/v1/admin/webhooks/private-addresses", secret: allScopes, status: 500, want: internal, echoesID: true},
		// Starting a network over is the operator's: a merchant's keys may neither read the bindings nor start one over.
		{method: "GET", path: "/api/v1/admin/treasury-bindings", secret: readOnly, status: 403, want: public403, echoesID: true},
		{method: "GET", path: "/api/v1/admin/treasury-bindings", secret: hooksOnly, status: 403, want: public403, echoesID: true},
		{method: "POST", path: "/api/v1/admin/treasury-bindings/" + id + "/start-over", secret: readOnly,
			body: `{"typed_name":"Tron","reason":"x","console_audit_event_id":"` + id + `"}`, status: 403, want: public403, echoesID: true},
		{method: "POST", path: "/api/v1/admin/treasury-bindings/not-a-uuid/start-over", secret: allScopes, status: 400,
			want: invalidID, echoesID: true},
		{method: "POST", path: "/api/v1/admin/treasury-bindings/" + id + "/start-over", secret: allScopes,
			body: `{"typed_name":"Tron","reason":"x","console_audit_event_id":"` + id + `"}`, status: 415,
			want: envelope("unsupported_media_type", "Content-Type must be application/json"), echoesID: true},
		{method: "GET", path: "/api/v1/admin/treasury-bindings", secret: allScopes, status: 500, want: internal, echoesID: true},
		// The doors that replaced CLI commands are the operator's: a merchant's keys reach none of them.
		{method: "POST", path: "/api/v1/admin/networks/" + id + "/clear-halt", secret: readOnly, status: 403, want: public403, echoesID: true},
		{method: "POST", path: "/api/v1/admin/networks/" + id + "/clear-halt", secret: hooksOnly, status: 403, want: public403, echoesID: true},
		{method: "POST", path: "/api/v1/admin/cases/" + id + "/resolve", secret: readOnly, status: 403, want: public403, echoesID: true},
		{method: "POST", path: "/api/v1/admin/cases/not-a-uuid/resolve", secret: allScopes, status: 400,
			want: invalidID, echoesID: true},
		{method: "POST", path: "/api/v1/admin/assets/" + id + "/capability", secret: readOnly, status: 403, want: public403, echoesID: true},
		{method: "POST", path: "/api/v1/admin/assets/" + id + "/capability", secret: hooksOnly, status: 403, want: public403, echoesID: true},
		{method: "GET", path: "/api/v1/admin/payout-sends", secret: readOnly, status: 403, want: public403, echoesID: true},
		{method: "POST", path: "/api/v1/admin/payout-sends", secret: readOnly, status: 403, want: public403, echoesID: true},
		{method: "POST", path: "/api/v1/admin/payout-sends", secret: hooksOnly, status: 403, want: public403, echoesID: true},
		{method: "GET", path: "/api/v1/admin/payout-sends", secret: allScopes, status: 500, want: internal, echoesID: true},
		{method: "POST", path: "/api/v1/admin/payouts/" + id + "/release", secret: readOnly, status: 403, want: public403, echoesID: true},
		{method: "POST", path: "/api/v1/admin/payouts/not-a-uuid/release", secret: allScopes, status: 400,
			want: invalidID, echoesID: true},
		// Both modes: a merchant's key may not set what an operator's payouts may spend.
		{method: "POST", path: "/api/v1/networks/" + id + "/fee-policy", secret: readOnly, status: 403, want: public403, echoesID: true},
		{method: "POST", path: "/api/v1/networks/not-a-uuid/fee-policy", secret: allScopes, status: 400,
			want: invalid("network id must be a uuid"), echoesID: true},
		{method: "POST", path: "/api/v1/networks/" + id + "/fee-policy", secret: allScopes, json: true,
			body:   `{"maximum_gas_limit":200000,"maximum_fee_per_gas_atomic":"1","maximum_total_fee_atomic":"1","change_reason":"x"}`,
			status: 500, want: envelope("internal_error", "the fee policy store is unavailable"), echoesID: true},

		// Fixture handlers have no repositories: a request that decodes panics, and the recovered 500 proves the order.
		{method: "GET", path: "/api/v1/coins?includeInactive=true", secret: allScopes, status: 400, want: invalid("this call takes no query parameters"), echoesID: true},
		// A call whose spec promises 400 for an unknown query parameter, and takes none, cursor and limit included. The
		// single merchant reads through getByID are in publicapi's TestASingleReadRefusesAnyQuery.
		{method: "GET", path: "/api/v1/webhook-deliveries/" + id + "?cursor=x", secret: allScopes, status: 400, want: invalid("this call takes no query parameters"), echoesID: true},
		{method: "GET", path: "/api/v1/admin/transactions/" + id + "/unrequested-arrivals?x=1", secret: allScopes, status: 400, want: invalid("this call takes no query parameters"), echoesID: true},
		{method: "GET", path: "/api/v1/admin/transactions/" + id + "/unrequested-arrivals?limit=1", secret: allScopes, status: 400, want: invalid("this call takes no query parameters"), echoesID: true},
		{method: "GET", path: "/api/v1/transactions/" + id + "/bitcoin-flow?x=1", secret: allScopes, status: 400, want: invalid("this call takes no query parameters"), echoesID: true},
		{method: "GET", path: "/api/v1/coins", secret: allScopes, status: 500, want: internal, echoesID: true},
		{method: "GET", path: "/api/v1/coins/" + id, secret: allScopes, status: 404},
		{method: "GET", path: "/api/v1/coins/" + id + "/tokens", secret: allScopes, status: 404},
		{method: "GET", path: "/api/v1/coins/" + id + "/resolve-token", secret: allScopes, status: 404},
		{method: "POST", path: "/api/v1/admin/rates/sources", secret: allScopes, body: `{"coin_code":"btc","provider":"gemini","enabled":true,"reason":"reviewed"}`, status: 415,
			want: `{"error":{"code":"unsupported_media_type","message":"Content-Type must be application/json"},"request_id":"route-table"}`, echoesID: true},
		{method: "POST", path: "/api/v1/admin/rates/sources", secret: readOnly, status: 403, want: public403, echoesID: true},
		// Who suspended a price source, and why, is the operator's: a merchant's read key never sees it.
		{method: "GET", path: "/api/v1/admin/rates/sources", secret: readOnly, status: 403, want: public403, echoesID: true},
		{method: "GET", path: "/api/v1/sweeps", secret: readOnly, status: 403, want: public403, echoesID: true},
		{method: "GET", path: "/api/v1/sweeps?network_id=x", secret: allScopes, status: 400,
			want: `{"error":{"code":"invalid_request","message":"network_id must be a uuid","field":"network_id"},"request_id":"route-table"}`, echoesID: true},
		{method: "POST", path: "/api/v1/sweeps/networks/" + id, secret: readOnly, status: 403, want: public403, echoesID: true},
		{method: "POST", path: "/api/v1/sweeps/networks/not-a-uuid", secret: allScopes, body: `{"enabled":false,"reason":"x"}`,
			status: 400, want: invalid("invalid network id"), echoesID: true},
		{method: "POST", path: "/api/v1/coins", secret: readOnly, status: 403, want: public403, echoesID: true},
		// A merchant's keys never change what a coin is priced from.
		{method: "POST", path: "/api/v1/coins/" + id + "/rate-sources", secret: readOnly, status: 403, want: public403, echoesID: true},
		{method: "POST", path: "/api/v1/coins/" + id + "/rate-sources", secret: hooksOnly, status: 403, want: public403, echoesID: true},
		{method: "POST", path: "/api/v1/coins", secret: allScopes, json: true, body: `{"code":"btc","unknown":true}`, status: 400, want: invalid("invalid request body"), echoesID: true},
		{method: "POST", path: "/api/v1/coins", secret: allScopes, json: true, body: ``, status: 400, want: invalid("invalid request body"), echoesID: true},
		{method: "POST", path: "/api/v1/coins", secret: allScopes, json: true, body: `{"code":`, status: 400, want: invalid("invalid request body"), echoesID: true},
		{method: "POST", path: "/api/v1/coins", secret: allScopes, json: true, body: `null`, status: 400, want: invalid("Invalid request body"), echoesID: true},
		{method: "POST", path: "/api/v1/coins", secret: allScopes, json: true, body: `{"code":"BTC USD","name":"x","symbol":"X"}`, status: 400, want: invalid("code must be 1-64 lowercase letters, digits, '-' or '_'"), echoesID: true},
		{method: "POST", path: "/api/v1/coins", secret: allScopes, json: true, body: `{"code":"btc","name":"Bitcoin","symbol":"BTC","rate_sources":{"kraken":"btcusd"}}`, status: 400, want: invalid("rate_sources.kraken: expected an uppercase Kraken pair ending in USD, e.g. XXBTZUSD"), echoesID: true},
		// A key alone creates no coin: the console's audit row names the person first.
		{method: "POST", path: "/api/v1/coins", secret: allScopes, json: true, body: `{"code":"btc","name":"Bitcoin","symbol":"BTC"}`, status: 400, want: invalid("console_audit_event_id is required"), echoesID: true},
		// As the merchant API's bodies: JSON alone, nothing after it, and a name a reader sees as it is.
		{method: "POST", path: "/api/v1/coins", secret: allScopes, body: `{"code":"btc","name":"Bitcoin","symbol":"BTC"}`, status: 415,
			want: envelope("unsupported_media_type", "Content-Type must be application/json"), echoesID: true},
		{method: "POST", path: "/api/v1/coins", secret: allScopes, json: true, body: `{"code":"btc","name":"Bitcoin","symbol":"BTC"} {"code":"r35b"}`, status: 400, want: invalid("invalid request body"), echoesID: true},
		{method: "POST", path: "/api/v1/coins", secret: allScopes, json: true, body: `{"code":"btc","name":"Bitcoin","symbol":"BTC"} garbage`, status: 400, want: invalid("invalid request body"), echoesID: true},
		{method: "POST", path: "/api/v1/networks", secret: allScopes, body: `{}`, status: 415,
			want: envelope("unsupported_media_type", "Content-Type must be application/json"), echoesID: true},
		{method: "POST", path: "/api/v1/networks", secret: allScopes, json: true, body: `{"chain_id":1,"unknown":true}`, status: 400, want: invalid("invalid request body"), echoesID: true},
		{method: "POST", path: "/api/v1/networks", secret: allScopes, json: true, body: `null`, status: 400, want: invalid("Invalid request body"), echoesID: true},
		{method: "POST", path: "/api/v1/networks", secret: allScopes, json: true, body: `{}`, status: 500, want: envelope("internal_error", "Dynamic EVM configuration store is unavailable"), echoesID: true},
		// One path, two keys: a merchant's read key lists the networks and never adds one.
		{method: "POST", path: "/api/v1/networks", secret: readOnly, body: `{}`, status: 403, want: public403, echoesID: true},
	}...)

	for _, r := range rows {
		name := r.method + " " + r.path
		if r.secret != "" {
			name += " as " + r.secret
		}
		if r.body != "" {
			name += " body " + r.body
		}
		t.Run(name, func(t *testing.T) {
			request := httptest.NewRequest(r.method, r.path, strings.NewReader(r.body))
			if r.json {
				request.Header.Set("Content-Type", "application/json")
			}
			request.Header.Set("X-Request-ID", requestID)
			if r.secret != "" {
				request.Header.Set("Authorization", "Bearer "+r.secret)
			}
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)

			body := response.Body.String()
			if response.Code != r.status {
				t.Fatalf("status = %d, want %d; body=%s", response.Code, r.status, body)
			}
			if r.want != "" && body != r.want {
				t.Fatalf("body = %s, want %s", body, r.want)
			}
			wantID := ""
			if r.echoesID {
				wantID = requestID
			}
			if got := response.Header().Get("X-Request-ID"); got != wantID {
				t.Fatalf("X-Request-ID = %q, want %q", got, wantID)
			}
			if r.status == 401 {
				if got := response.Header().Get("WWW-Authenticate"); got != bearerChallenge {
					t.Fatalf("WWW-Authenticate = %q, want %q", got, bearerChallenge)
				}
			}
			for _, leak := range []string{"strconv", "json:", "EOF", "unexpected"} {
				if strings.Contains(body, leak) {
					t.Fatalf("body leaks decoder text %q: %s", leak, body)
				}
			}
		})
	}
}
