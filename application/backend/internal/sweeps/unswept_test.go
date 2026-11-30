package sweeps

import (
	"testing"

	"fiatless/internal/testutil"
	"fiatless/pkg/chainhash"

	"gorm.io/gorm"
)

// Migration 180: a credit stays owed a sweep until a confirmed sweep of its wallet and asset created after it confirmed,
// or a zero or below-policy verdict decided after it, handles it. A sweep the chain failed never does, a verdict another
// answer replaced owes it again, and the week set again from history agrees. The runtime role writes the verdicts.
func TestAnUnsweptCreditLeavesOnlyForAConfirmedSweepOrABalanceVerdict(t *testing.T) {
	t.Parallel()
	f := newPlannerFixture(t, xrplPlannerSeed())
	wallet, _ := f.wallet(t, f.native)
	f.credit(t, wallet, f.native, "25")
	owed := func(want int64, step string) {
		t.Helper()
		if kept := f.count(t, `SELECT count(*) FROM unswept_deposit_credits WHERE deposit_wallet_id = ?`,
			wallet); kept != want {
			t.Fatalf("%s: %d credits owed, want %d", step, kept, want)
		}
	}
	answer := func(verdict string) {
		t.Helper()
		testutil.MustExec(t, f.runtime, `
			INSERT INTO sweep_verdicts (deposit_wallet_id, chain_asset_id, verdict, decided_at)
			VALUES (?, ?, ?, clock_timestamp())
			ON CONFLICT (deposit_wallet_id, chain_asset_id) DO UPDATE
			   SET verdict = EXCLUDED.verdict, decided_at = EXCLUDED.decided_at`, wallet, f.native, verdict)
	}
	// Set the asset's week again from history, as a policy set does.
	again := func() {
		t.Helper()
		testutil.MustExec(t, f.db, `DELETE FROM chain_sweep_policies WHERE chain_asset_id = ?`, f.native)
		f.policy(t, f.native, "0.000001", "0")
	}
	owed(1, "a confirmed credit")
	answer("below_threshold")
	owed(0, "a below-policy verdict after it")
	again()
	owed(0, "a below-policy verdict, the week set again")
	answer("treasury_refuses")
	owed(1, "another answer in its place")
	answer("zero_balance")
	owed(0, "a zero verdict after it")
	testutil.MustExec(t, f.runtime, `DELETE FROM sweep_verdicts WHERE deposit_wallet_id = ?`, wallet)
	owed(1, "its verdict gone")

	sweep := f.move(t, f.db, "sweep", f.native, wallet, nil)
	owed(1, "a queued sweep")
	landed := func(status, failure string) {
		t.Helper()
		testutil.WithTriggersDisabled(t, f.db, "withdrawals", func(tx *gorm.DB) {
			testutil.MustExec(t, tx, `
				UPDATE withdrawals
				   SET status = ?, failure_code = NULLIF(?, ''), failure_message = NULLIF(?, ''),
				       failure_retryable = CASE WHEN ? = '' THEN NULL ELSE false END,
				       chain_transaction_id = (SELECT id FROM chain_transactions WHERE blockchain_id = ? LIMIT 1),
				       tx_hash = ?, broadcast_at = clock_timestamp(), next_attempt_at = NULL,
				       completed_at = clock_timestamp(), updated_at = clock_timestamp()
				 WHERE id = ?`, status, failure, failure, failure, f.network, f.hash(t, chainhash.Transaction, "ef"), sweep)
		})
	}
	landed("failed", "protocol_execution_failed")
	owed(1, "a sweep the chain failed")
	again()
	owed(1, "a sweep the chain failed, the week set again")
	landed("confirmed", "")
	owed(0, "a confirmed sweep created after it")
	again()
	owed(0, "a confirmed sweep, the week set again")
	landed("failed", "protocol_execution_failed")
	owed(1, "a confirmed sweep a reorg turned failed")
	testutil.CheckCustodyTotals(t, f.db)
}
