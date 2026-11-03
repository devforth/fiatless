package server

import (
	"bytes"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"fiatless/internal/testutil"
)

// Ready, as a halt is, and named: a recovery that holds every payout clears only when an operator accepts it.
func TestReadinessNamesAnOpenRecovery(t *testing.T) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	defer cleanup()
	owner := testutil.NewPostgresDB(t)
	router, _ := readinessFixture(t, openRuntimeDatabase(t, owner))
	const named = "a point-in-time recovery (%s) holds every payout, sweep and new deposit address until an " +
		"operator accepts it: run fiatless recovery-status"
	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	errorsLogged := func() int {
		return strings.Count(logged.String(), "level=ERROR msg=\"a point-in-time recovery holds")
	}

	accept := testutil.OpenRecoveryHold(t, owner)
	report, code := getReadiness(t, router)
	if code != http.StatusOK || report.Status != readinessReady ||
		!strings.Contains(checkDetail(report, "money_lanes"), strings.Replace(named, "%s", "declared", 1)) {
		t.Fatalf("readiness during a recovery = %d %+v", code, report)
	}
	getReadiness(t, router)
	if got := errorsLogged(); got != 1 {
		t.Fatalf("the hold was logged %d times over two probes, want once", got)
	}
	// RecoveryHoldOpen pages on it.
	requireGauge(t, renderAsRuntime(t, owner, nil), "fiatless_recovery_hold_open", 1, 0)
	accept()
	if report, _ := getReadiness(t, router); strings.Contains(checkDetail(report, "money_lanes"), "recovery") {
		t.Fatalf("readiness after the recovery still names it: %+v", report)
	}
	requireGauge(t, renderAsRuntime(t, owner, nil), "fiatless_recovery_hold_open", 0, 0)
	// No hold yet, but the database is not the cluster this deployment recorded.
	testutil.MustExec(t, owner, `
		INSERT INTO database_identities (system_identifier, timeline)
		SELECT system_identifier, timeline + 1 FROM public.database_identity_now()`)
	if report, _ := getReadiness(t, router); !strings.Contains(checkDetail(report, "money_lanes"),
		strings.Replace(named, "%s", "database_identity_changed", 1)) {
		t.Fatalf("readiness on a changed database = %+v", report)
	}
	if got := errorsLogged(); got != 2 {
		t.Fatalf("the second hold was logged %d times in all, want twice", got)
	}
	requireGauge(t, renderAsRuntime(t, owner, nil), "fiatless_recovery_hold_open", 1, 0)
}
