package app_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/app"
	"github.com/devforth/fiatless/application/backend/internal/server"
)

// /readyz as a holder of secret reads it: its details go to an admin:metrics key alone.
func readyz(secret string) *http.Request {
	request := httptest.NewRequest(http.MethodGet, "/readyz", nil)
	request.Header.Set("Authorization", "Bearer "+secret)
	return request
}

// What is left out is not silent: /readyz degrades on it alone, names each one with why, and leaks no secret.
func TestReadinessNamesWhatWasLeftOutAndWhy(t *testing.T) {
	application := app.ComposeWithAChainAndANetworkLeftOut(t)

	response := httptest.NewRecorder()
	server.NewRouter(application).ServeHTTP(response, readyz(app.ReadinessAPIKey))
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
		"EVM (Ethereum/BSC): network eip155:80003:", "EVM RPC chain ID 137 differs from configured 80003",
	} {
		if !strings.Contains(detail, want) {
			t.Fatalf("the chains check %q does not say %q", detail, want)
		}
	}
	body := response.Body.String()
	for _, secret := range []string{"abandon", "rpc-path-secret", "query-secret"} {
		if strings.Contains(body, secret) {
			t.Fatalf("the unauthenticated /readyz body leaked %q: %s", secret, body)
		}
	}
}

// While what was left out waits to compose, /readyz says when it is tried next.
func TestReadinessNamesTheNextCompositionAttempt(t *testing.T) {
	application := app.ComposeWithAChainAndANetworkLeftOut(t)
	ctx, recompose := context.WithCancelCause(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		application.RetryLeftOutChains(ctx, time.Hour, time.Hour, recompose)
	}()
	t.Cleanup(func() {
		recompose(nil)
		<-done
	})
	var next time.Time
	for deadline := time.Now().Add(10 * time.Second); next.IsZero(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the retry never scheduled an attempt")
		}
		next = application.LeftOut().NextAttempt
	}

	response := httptest.NewRecorder()
	server.NewRouter(application).ServeHTTP(response, readyz(app.ReadinessAPIKey))
	var report struct {
		Checks []struct {
			Name   string `json:"name"`
			Status string `json:"status"`
			Detail string `json:"detail"`
		} `json:"checks"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &report); err != nil {
		t.Fatalf("decode /readyz: %v", err)
	}
	for _, check := range report.Checks {
		if check.Name != "chains" {
			continue
		}
		for _, want := range []string{
			"next composition attempt at " + next.UTC().Format(time.RFC3339) + " (0 so far)",
			"Bitcoin: initialize: invalid bitcoin address type", "EVM RPC chain ID 137 differs from configured 80003",
		} {
			if check.Status != "failed" || !strings.Contains(check.Detail, want) {
				t.Fatalf("the chains check %s %q does not say %q", check.Status, check.Detail, want)
			}
		}
		return
	}
	t.Fatal("/readyz has no chains check")
}
