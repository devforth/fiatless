package server

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"fiatless/internal/app"
	appchains "fiatless/internal/app/chains"
	"fiatless/internal/config"
	"fiatless/internal/routes/publicapi"
)

// TestRouteTable pins what every registered route answers an unauthenticated
// caller, plus the router-level behaviour a router swap could change: 404 for
// unknown paths and trailing slashes, 405 for wrong methods and HEAD, middleware
// running only for matched routes, and the request-decoding error bodies. It
// drives the router only through ServeHTTP, so it runs unchanged against the
// router before and after a swap.
func TestRouteTable(t *testing.T) {
	const allScopes, readOnly = "all-scopes-secret", "read-only-secret"
	allDigest := sha256.Sum256([]byte(allScopes))
	readDigest := sha256.Sum256([]byte(readOnly))
	keysJSON := fmt.Sprintf(`[
		{"id":"all","project_id":"00000000-0000-0000-0000-000000000001","sha256":%q,"scopes":["ledger:read","wallets:write","withdrawals:write","webhooks:manage","admin:metrics","admin:chains","admin:sweep"]},
		{"id":"ro","project_id":"00000000-0000-0000-0000-000000000001","sha256":%q,"scopes":["ledger:read"]}]`,
		hex.EncodeToString(allDigest[:]), hex.EncodeToString(readDigest[:]))
	a := &app.App{
		Config: &config.Config{APIAuth: config.APIAuthConfig{KeysJSON: keysJSON}},
		Chains: []appchains.Chain{allRouteFixtureChain{}},
	}
	router := newRouter(a, publicapi.NewHandler(nil, config.APICursorConfig{
		KeyID: "test-v1", HMACKey: "a2tra2tra2tra2tra2tra2tra2tra2tra2tra2tra2s", TTL: 15 * time.Minute,
	}, config.WebhookConfig{}))
	registerHealthRoutes(router, nil)

	const requestID = "route-table"
	const id = "0f9e8d7c-6b5a-4f3e-8d1c-2b3a4c5d6e7f"
	const (
		legacy401 = `{"error":"unauthorized","request_id":"route-table"}`
		public401 = `{"error":{"code":"authentication_required","message":"authentication required"},"request_id":"route-table"}`
		legacy403 = `{"error":"forbidden","request_id":"route-table"}`
		public403 = `{"error":{"code":"permission_denied","message":"permission denied"},"request_id":"route-table"}`
		internal  = `{"error":"internal error","request_id":"route-table"}`
	)
	invalid := func(field string) string {
		return `{"error":"invalid request field: ` + field + `","request_id":"route-table"}`
	}

	type row struct {
		method, path string
		secret, body string // an empty secret sends no Authorization header
		status       int
		want         string // exact body; "" leaves the body unpinned
		echoesID     bool   // X-Request-ID comes back: the middleware ran
	}
	unauthenticated := []row{
		{method: "GET", path: "/api/v1/networks", status: 401, want: public401},
		{method: "GET", path: "/api/v1/assets", status: 401, want: public401},
		{method: "GET", path: "/api/v1/rates", status: 401, want: public401},
		{method: "POST", path: "/api/v1/rates/sources", status: 401, want: public401},
		{method: "POST", path: "/api/v1/wallets", status: 401, want: public401},
		{method: "GET", path: "/api/v1/wallets", status: 401, want: public401},
		{method: "GET", path: "/api/v1/wallets/" + id, status: 401, want: public401},
		{method: "GET", path: "/api/v1/balances", status: 401, want: public401},
		{method: "GET", path: "/api/v1/transactions", status: 401, want: public401},
		{method: "GET", path: "/api/v1/transactions/" + id, status: 401, want: public401},
		{method: "POST", path: "/api/v1/withdrawals", status: 401, want: public401},
		{method: "GET", path: "/api/v1/withdrawals/" + id, status: 401, want: public401},
		{method: "POST", path: "/api/v1/webhook-endpoints", status: 401, want: public401},
		{method: "GET", path: "/api/v1/webhook-endpoints", status: 401, want: public401},
		{method: "POST", path: "/api/v1/webhook-endpoints/" + id + "/disable", status: 401, want: public401},
		{method: "POST", path: "/api/v1/webhook-endpoints/" + id + "/rotate-secret", status: 401, want: public401},
		{method: "GET", path: "/api/v1/webhook-deliveries", status: 401, want: public401},
		{method: "POST", path: "/api/v1/webhook-deliveries/" + id + "/replay", status: 401, want: public401},

		{method: "GET", path: "/api/v1/metrics", status: 401, want: legacy401},
		{method: "GET", path: "/api/v1/blockchains/evm/available", status: 401, want: legacy401},
		{method: "POST", path: "/api/v1/blockchains", status: 401, want: legacy401},
		{method: "GET", path: "/api/v1/blockchains/" + id + "/tokens/describe?contract=x", status: 401, want: legacy401},
		{method: "POST", path: "/api/v1/blockchains/" + id + "/assets", status: 401, want: legacy401},
		{method: "POST", path: "/api/v1/blockchains/" + id + "/assets/" + id + "/enable", status: 401, want: legacy401},
		{method: "GET", path: "/api/v1/tokens", status: 401, want: legacy401},
		{method: "GET", path: "/api/v1/tokens/" + id, status: 401, want: legacy401},
		{method: "GET", path: "/api/v1/coins", status: 401, want: legacy401},
		{method: "POST", path: "/api/v1/coins", status: 401, want: legacy401},
		{method: "GET", path: "/api/v1/coins/" + id, status: 401, want: legacy401},
		{method: "GET", path: "/api/v1/coins/" + id + "/tokens", status: 401, want: legacy401},
		{method: "GET", path: "/api/v1/coins/" + id + "/resolve-token", status: 401, want: legacy401},
		{method: "GET", path: "/api/v1/chains", status: 401, want: legacy401},
		{method: "GET", path: "/api/v1/chains/" + id, status: 401, want: legacy401},
		{method: "GET", path: "/api/v1/chains/" + id + "/networks", status: 401, want: legacy401},
		{method: "POST", path: "/api/v1/sweeps/sessions", status: 401, want: legacy401},
		{method: "GET", path: "/api/v1/sweeps/sessions", status: 401, want: legacy401},
		{method: "GET", path: "/api/v1/sweeps/assets", status: 401, want: legacy401},
		{method: "POST", path: "/api/v1/sweeps/assets/" + id, status: 401, want: legacy401},

		{method: "GET", path: "/api/v1/bitcoin/bc1qaddress/balance", status: 401, want: legacy401},
		{method: "GET", path: "/api/v1/bitcoin/tokens", status: 401, want: legacy401},
		{method: "GET", path: "/api/v1/bitcoin/main-wallet/address", status: 401, want: legacy401},
		{method: "POST", path: "/api/v1/bitcoin/validate-address", status: 401, want: legacy401},
		{method: "GET", path: "/api/v1/ethereum/1/0xaddress/balance", status: 401, want: legacy401},
		{method: "GET", path: "/api/v1/ethereum/1/tokens", status: 401, want: legacy401},
		{method: "GET", path: "/api/v1/ethereum/1/main-wallet/address", status: 401, want: legacy401},
		{method: "POST", path: "/api/v1/ethereum/1/validate-address", status: 401, want: legacy401},
		{method: "GET", path: "/api/v1/tron/main-wallet/address", status: 401, want: legacy401},
		{method: "GET", path: "/api/v1/tron/tokens", status: 401, want: legacy401},
		{method: "POST", path: "/api/v1/tron/validate-address", status: 401, want: legacy401},
		{method: "GET", path: "/api/v1/solana/Address/balance", status: 401, want: legacy401},
		{method: "GET", path: "/api/v1/solana/tokens", status: 401, want: legacy401},
		{method: "GET", path: "/api/v1/solana/main-wallet/address", status: 401, want: legacy401},
		{method: "POST", path: "/api/v1/solana/validate-address", status: 401, want: legacy401},
		{method: "GET", path: "/api/v1/xrpl/rAddress/balance", status: 401, want: legacy401},
		{method: "GET", path: "/api/v1/xrpl/tokens", status: 401, want: legacy401},
		{method: "GET", path: "/api/v1/xrpl/main-wallet/address", status: 401, want: legacy401},
		{method: "POST", path: "/api/v1/xrpl/validate-address", status: 401, want: legacy401},
	}
	if len(unauthenticated) != len(apiRoutePolicies) {
		t.Fatalf("table has %d unauthenticated rows, policy table has %d routes", len(unauthenticated), len(apiRoutePolicies))
	}
	for i := range unauthenticated {
		unauthenticated[i].echoesID = true
	}

	rows := append(unauthenticated, []row{
		// Routes outside the API surface, and the router's own answers.
		{method: "GET", path: "/livez", status: 200, want: "ok\n", echoesID: true},
		{method: "GET", path: "/readyz", status: 503, echoesID: true},
		{method: "GET", path: "/static/missing.txt", status: 404, echoesID: true},
		{method: "GET", path: "/api/v1/does-not-exist", status: 404},
		{method: "GET", path: "/api/v1/tokens/", status: 404},
		{method: "GET", path: "/api/v1/ethereum/1", status: 404},
		{method: "GET", path: "/api/v1/bitcoin", status: 404},
		{method: "POST", path: "/api/v1/tokens", status: 405},
		{method: "GET", path: "/api/v1/blockchains", status: 405},
		{method: "POST", path: "/api/v1/bitcoin/tokens", status: 405},
		{method: "GET", path: "/api/v1/tron/validate-address", status: 405},
		{method: "HEAD", path: "/api/v1/networks", status: 405},
		{method: "HEAD", path: "/api/v1/tokens", status: 405},
		{method: "HEAD", path: "/livez", status: 405},
		{method: "DELETE", path: "/livez", status: 405},

		// Wrong credential, then a right credential with the wrong scope.
		{method: "GET", path: "/api/v1/tokens", secret: "not-a-key", status: 401, want: legacy401, echoesID: true},
		{method: "GET", path: "/api/v1/metrics", secret: readOnly, status: 403, want: legacy403, echoesID: true},
		{method: "POST", path: "/api/v1/wallets", secret: readOnly, status: 403, want: public403, echoesID: true},

		// Request decoding. The fixture handlers have no repositories, so a
		// request that decodes reaches the handler and panics; the recovered
		// 500 proves the middleware order, and every 400 proves the decoder
		// ran first and named the field without leaking the parser's text.
		{method: "GET", path: "/api/v1/tokens?includeInactive=maybe", secret: allScopes, status: 400, want: invalid("IncludeInactive"), echoesID: true},
		{method: "GET", path: "/api/v1/tokens?includeInactive=", secret: allScopes, status: 400, want: invalid("IncludeInactive"), echoesID: true},
		{method: "GET", path: "/api/v1/chains?includeInactive=1", secret: allScopes, status: 500, want: internal, echoesID: true},
		{method: "GET", path: "/api/v1/coins/" + id + "/tokens?includeInactive=false", secret: allScopes, status: 500, want: internal, echoesID: true},
		{method: "GET", path: "/api/v1/ethereum/abc/tokens", secret: allScopes, status: 400, want: invalid("ChainID"), echoesID: true},
		{method: "GET", path: "/api/v1/ethereum/99999999999999999999/tokens", secret: allScopes, status: 400, want: invalid("ChainID"), echoesID: true},
		{method: "GET", path: "/api/v1/ethereum/1/0xabc/balance?include_eth=yes", secret: allScopes, status: 400, want: invalid("IncludeETH"), echoesID: true},
		{method: "GET", path: "/api/v1/ethereum/1/0xabc/balance?include_erc20=x&include_eth=y", secret: allScopes, status: 400, want: invalid("IncludeERC20"), echoesID: true},
		{method: "POST", path: "/api/v1/tron/validate-address", secret: allScopes, body: `{"address":"TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"}`, status: 200, want: `{"valid":true}`, echoesID: true},
		{method: "POST", path: "/api/v1/tron/validate-address", secret: allScopes, body: `{"address":"nope"}`, status: 200, want: `{"valid":false,"error":"invalid address"}`, echoesID: true},
		{method: "POST", path: "/api/v1/tron/validate-address", secret: allScopes, body: `{"address":"x","extra":1}`, status: 400, want: invalid("Payload"), echoesID: true},
		{method: "POST", path: "/api/v1/tron/validate-address", secret: allScopes, body: ``, status: 400, want: invalid("Payload"), echoesID: true},
		{method: "POST", path: "/api/v1/tron/validate-address", secret: allScopes, body: `{"address":`, status: 400, want: invalid("Payload"), echoesID: true},
		{method: "POST", path: "/api/v1/tron/validate-address", secret: allScopes, body: `null`, status: 400, want: `{"error":"request body is required","request_id":"route-table"}`, echoesID: true},
		{method: "POST", path: "/api/v1/ethereum/1/validate-address", secret: allScopes, body: `{"address":"0x52908400098527886E0F7030069857D2E4169EE7"}`, status: 200, want: `{"valid":true}`, echoesID: true},
		{method: "POST", path: "/api/v1/xrpl/validate-address", secret: allScopes, body: `{"address":"rHsMGQEkVNJmpGWs8XUBoTBiAAbwxZN5v3"}`, status: 200, want: `{"valid":true}`, echoesID: true},
		{method: "POST", path: "/api/v1/solana/validate-address", secret: allScopes, body: `{"address":"not base58!"}`, status: 200, want: `{"valid":false,"error":"invalid address"}`, echoesID: true},
		// The publicapi decoder demands the media type before it reads a byte, so
		// a body sent without one is refused whatever it contains.
		{method: "POST", path: "/api/v1/rates/sources", secret: allScopes, body: `{"coin_code":"btc","provider":"gemini","enabled":true,"reason":"reviewed"}`, status: 415,
			want: `{"error":{"code":"unsupported_media_type","message":"Content-Type must be application/json"},"request_id":"route-table"}`, echoesID: true},
		{method: "POST", path: "/api/v1/rates/sources", secret: readOnly, status: 403, want: public403, echoesID: true},
		// The coin door validates before it touches the store: a refused body
		// names what is wrong, and one that passes reaches the nil repository
		// fixture and is recovered as the 500 the other fixtures produce.
		{method: "POST", path: "/api/v1/coins", secret: readOnly, status: 403, want: legacy403, echoesID: true},
		{method: "POST", path: "/api/v1/coins", secret: allScopes, body: `{"code":"btc","unknown":true}`, status: 400, want: invalid("Payload"), echoesID: true},
		{method: "POST", path: "/api/v1/coins", secret: allScopes, body: `null`, status: 400, want: `{"error":"Invalid request body","request_id":"route-table"}`, echoesID: true},
		{method: "POST", path: "/api/v1/coins", secret: allScopes, body: `{"code":"BTC USD","name":"x","symbol":"X"}`, status: 400, want: `{"error":"code must be 1-64 lowercase letters, digits, '-' or '_'","request_id":"route-table"}`, echoesID: true},
		{method: "POST", path: "/api/v1/coins", secret: allScopes, body: `{"code":"btc","name":"Bitcoin","symbol":"BTC","rate_sources":{"kraken":"btcusd"}}`, status: 400, want: `{"error":"rate_sources.kraken: expected an uppercase Kraken pair ending in USD, e.g. XXBTZUSD","request_id":"route-table"}`, echoesID: true},
		{method: "POST", path: "/api/v1/coins", secret: allScopes, body: `{"code":"btc","name":"Bitcoin","symbol":"BTC"}`, status: 500, want: internal, echoesID: true},
		{method: "POST", path: "/api/v1/blockchains", secret: allScopes, body: `{"chain_id":1,"unknown":true}`, status: 400, want: invalid("Payload"), echoesID: true},
		{method: "POST", path: "/api/v1/blockchains", secret: allScopes, body: `null`, status: 400, want: `{"error":"Invalid request body","request_id":"route-table"}`, echoesID: true},
		{method: "POST", path: "/api/v1/blockchains", secret: allScopes, body: `{}`, status: 500, want: `{"error":"Dynamic EVM configuration store is unavailable","request_id":"route-table"}`, echoesID: true},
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
