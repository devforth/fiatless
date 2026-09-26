package app_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"fiatless/internal/app"
	"fiatless/internal/server"
)

// What is left out is not silent: /readyz degrades on it alone, names each one with why, and leaks no secret.
func TestReadinessNamesWhatWasLeftOutAndWhy(t *testing.T) {
	application := app.ComposeWithAChainAndANetworkLeftOut(t)

	response := httptest.NewRecorder()
	server.NewRouter(application).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("/readyz = %d, want 503 while a chain and a network are left out: %s",
			response.Code, response.Body.String())
	}
	var report struct {
		Status string `json:"status"`
		Checks []struct {
			Name   string `json:"name"`
			Status string `json:"status"`
			Detail string `json:"detail"`
		} `json:"checks"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &report); err != nil {
		t.Fatalf("decode /readyz: %v", err)
	}
	if report.Status != "degraded" {
		t.Fatalf("status = %q, want degraded", report.Status)
	}
	var detail string
	for _, check := range report.Checks {
		if check.Status == "failed" && check.Name != "chains" {
			t.Fatalf("check %s failed too (%s), so the degradation is not the left-out ones' alone",
				check.Name, check.Detail)
		}
		if check.Name == "chains" {
			detail = check.Detail
		}
	}
	for _, want := range []string{
		"Bitcoin: initialize: invalid bitcoin address type",
		"EVM (Ethereum/BSC): network eip155:80003:", "API-key reference is unresolved",
	} {
		if !strings.Contains(detail, want) {
			t.Fatalf("the chains check %q does not say %q", detail, want)
		}
	}
	body := response.Body.String()
	for _, secret := range []string{"abandon", "rpc-path-secret", "query-secret", "app-indexer-key"} {
		if strings.Contains(body, secret) {
			t.Fatalf("the unauthenticated /readyz body leaked %q: %s", secret, body)
		}
	}
}
