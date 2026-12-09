package server

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/tasks"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

func TestRateProviderOutageDoesNotDisableCustodyReadiness(t *testing.T) {
	runtimeDB := openRuntimeDatabase(t, testutil.NewPostgresDB(t))
	router, scheduler := readinessFixture(t, runtimeDB)
	cycle := 100 * time.Millisecond
	if err := tasks.Schedule(scheduler, runtimeDB, tasks.Task{
		Name: "market-rates", Timeout: time.Second, CycleDelay: &cycle, Optional: true,
		Do: func(context.Context) error { return errors.New("rate providers unavailable") },
	}); err != nil {
		t.Fatal(err)
	}
	// Failures are still recorded; only readiness ignores this reference-data lane.
	waitForConsecutiveFailures(t, runtimeDB, "market-rates", consecutiveFailureBudget)
	if report, code := getReadiness(t, router); code != http.StatusOK || report.Status != readinessReady {
		t.Fatalf("reference provider outage disabled custody: %d %+v", code, report)
	}
}
