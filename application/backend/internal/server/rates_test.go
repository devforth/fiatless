package server

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"fiatless/internal/app"
	"fiatless/internal/config"
)

func TestRatesRouteIsProtectedInMainnetAndTestnet(t *testing.T) {
	reader := sha256.Sum256([]byte("rate-reader"))
	writer := sha256.Sum256([]byte("rate-writer"))
	keys := fmt.Sprintf(`[
		{"id":"reader","project_id":"00000000-0000-0000-0000-000000000001","sha256":%q,"scopes":["ledger:read"]},
		{"id":"writer","project_id":"00000000-0000-0000-0000-000000000001","sha256":%q,"scopes":["wallets:write"]}
	]`, hex.EncodeToString(reader[:]), hex.EncodeToString(writer[:]))
	for _, mode := range []config.Mode{config.ModeMainnet, config.ModeTestnet} {
		t.Run(string(mode), func(t *testing.T) {
			router := newRouter(&app.App{Config: &config.Config{
				Mode: mode, APIAuth: config.APIAuthConfig{KeysJSON: keys},
			}}, mainnetPublicRouteFixture{})
			for _, test := range []struct {
				secret string
				status int
				code   string
			}{
				{"", http.StatusUnauthorized, "authentication_required"},
				{"rate-writer", http.StatusForbidden, "permission_denied"},
				{"rate-reader", http.StatusServiceUnavailable, "rates_unavailable"},
			} {
				request := httptest.NewRequest(http.MethodGet, "/api/v1/rates", nil)
				request.Header.Set("X-Request-ID", "rate-route")
				if test.secret != "" {
					request.Header.Set("Authorization", "Bearer "+test.secret)
				}
				response := httptest.NewRecorder()
				router.ServeHTTP(response, request)
				assertStructuredAuthError(t, response, test.status, test.code, "rate-route")
			}
		})
	}
}
