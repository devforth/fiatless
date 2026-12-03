package server

import (
	"fmt"
	"testing"
	"time"
)

// A history that spent its attempts counts until history-resume enrolls it again; another failure does not.
func TestAHistoryThatSpentItsAttemptsIsCountedUntilItIsResumed(t *testing.T) {
	db, n := evmMoneyNetwork(t)
	failHistory := func(wallet moneyWallet, code string) {
		t.Helper()
		mustSeed(t, n.db, `UPDATE deposit_wallets SET history_sync_status = 'failed', history_sync_failure_code = ?,
			history_sync_failure_message = 'Wallet history synchronization could not be completed.' WHERE id = ?`,
			code, wallet.depositID)
	}
	exhausted := n.depositWallet(t)
	n.historyJob(t, exhausted, "failed", 3*time.Hour, 2*time.Hour)
	failHistory(exhausted, "history_backfill_attempts_exhausted")
	refused := n.depositWallet(t)
	n.historyJob(t, refused, "failed", 3*time.Hour, 2*time.Hour)
	failHistory(refused, "history_address_used_before")
	resumed := n.depositWallet(t)
	n.historyJob(t, resumed, "failed", 3*time.Hour, 2*time.Hour)
	n.historyJob(t, resumed, "pending", time.Hour, 0)

	rendered := renderAsRuntime(t, db, nil)
	requireGauge(t, rendered, fmt.Sprintf(`fiatless_history_backfill_attempts_exhausted{network="%s",network_id="%s"}`,
		n.code(), n.blockchainID), 1, 0)
	requireGauge(t, rendered, `fiatless_history_backfill_jobs{status="failed"}`, 3, 0)
	requireGauge(t, rendered, `fiatless_history_backfill_jobs{status="pending"}`, 1, 0)
}
