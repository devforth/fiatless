package app_test

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/app"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/server"
)

// A network halted by its node's reset composes at the next start in its halted state: /readyz names the halt and its
// reason under money_lanes, and does not report a chain left out.
func TestANetworkHaltedByANodeResetComposesHaltedAndReadinessNamesTheHalt(t *testing.T) {
	application := app.StartedOnceThenHaltedByANodeReset(t)()
	if len(application.ChainFailures) != 0 || len(application.Chains) != 1 {
		t.Fatalf("the halted network did not compose at the next start: %d chains, left out %v",
			len(application.Chains), application.ChainFailures)
	}
	response := httptest.NewRecorder()
	server.NewRouter(application).ServeHTTP(response, readyz(app.ReadinessAPIKey))
	var report struct {
		Checks []readinessCheck `json:"checks"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &report); err != nil {
		t.Fatalf("decode /readyz: %v", err)
	}
	checks := map[string]readinessCheck{}
	for _, check := range report.Checks {
		checks[check.Name] = check
	}
	if chains := checks["chains"]; chains.Status != "ok" {
		t.Fatalf("/readyz chains = %s %q, want ok: the halted network composed", chains.Status, chains.Detail)
	}
	if lanes := checks["money_lanes"]; lanes.Status != "ok" ||
		!strings.Contains(lanes.Detail, "1 checkpoint(s) halted: ") ||
		!strings.Contains(lanes.Detail, "("+scan.NodeHeadBelowCheckpoint+")") {
		t.Fatalf("/readyz money_lanes = %s %q, want the halt and its reason named", lanes.Status, lanes.Detail)
	}
}
