package server

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"fiatless/internal/tasks"
	"fiatless/internal/testutil"
)

func TestRateProviderOutageDoesNotDisableCustodyReadiness(t *testing.T) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	runtimeDB := openRuntimeDatabase(t, testutil.NewPostgresDB(t))
	router, scheduler := readinessFixture(t, runtimeDB)
	cycle := 100 * time.Millisecond
	if err := tasks.Schedule(scheduler, tasks.Task{
		Name: "market-rates", Timeout: time.Second, CycleDelay: &cycle, Optional: true,
		Do: func(context.Context) error { return errors.New("rate providers unavailable") },
	}); err != nil {
		t.Fatal(err)
	}
	// The real runner still records failures; only readiness ignores this
	// reference-data lane. Custody lanes retain their existing failure policy.
	waitForConsecutiveFailures(t, runtimeDB, "market-rates", consecutiveFailureBudget)
	if report, code := getReadiness(t, router); code != http.StatusOK || report.Status != readinessReady {
		t.Fatalf("reference provider outage disabled custody: %d %+v", code, report)
	}
}
