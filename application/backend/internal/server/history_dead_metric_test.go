package server

import (
	"testing"
	"time"

	"fiatless/internal/testutil"
)

// history-resume leaves the dead generation dead; once a newer one exists the wallet is no operator work.
func TestADeadHistoryJobANewerGenerationReplacedIsNotCounted(t *testing.T) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	defer cleanup()

	db, n := evmMoneyNetwork(t)
	resumed := n.depositWallet(t)
	n.historyJob(t, resumed, "dead", 3*time.Hour, 2*time.Hour)
	n.historyJob(t, resumed, "completed", time.Hour, 10*time.Minute)
	waiting := n.depositWallet(t)
	n.historyJob(t, waiting, "dead", 3*time.Hour, 2*time.Hour)
	n.historyJob(t, waiting, "pending", time.Hour, 0)
	diedTwice := n.depositWallet(t)
	n.historyJob(t, diedTwice, "dead", 3*time.Hour, 2*time.Hour)
	n.historyJob(t, diedTwice, "dead", time.Hour, 10*time.Minute)
	n.historyJob(t, n.depositWallet(t), "dead", 3*time.Hour, time.Hour)

	rendered := renderAsRuntime(t, db, nil)
	requireGauge(t, rendered, `fiatless_history_backfill_jobs{status="dead"}`, 2, 0)
	requireGauge(t, rendered, `fiatless_history_backfill_jobs{status="completed"}`, 1, 0)
	requireGauge(t, rendered, `fiatless_history_backfill_jobs{status="pending"}`, 1, 0)
}
