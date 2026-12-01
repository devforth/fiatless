package sweeps

import (
	"strings"
	"testing"

	"fiatless/internal/testutil"
	"fiatless/pkg/chainhash"

	"github.com/google/uuid"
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
		f.landSweep(t, sweep, status, failure)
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

// The sweep's transaction as its lane ends it: confirmed, or failed by the chain with failure.
func (f *plannerFixture) landSweep(t *testing.T, sweep uuid.UUID, status, failure string) {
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

// A sweep handles only what it was planned over: a credit that confirmed after it was planned, another asset's of its
// wallet and another wallet's all stay owed once it confirms; the credit it was planned over leaves.
func TestAConfirmedSweepHandlesOnlyTheCreditsItWasPlannedOver(t *testing.T) {
	t.Parallel()
	f := newPlannerFixture(t, evmPlannerSeed())
	wallet, _ := f.wallet(t, f.native, f.token)
	other, _ := f.wallet(t, f.native)
	// Before the sweep is planned, so only their wallet or asset keeps the last two owed.
	f.credit(t, wallet, f.native, "25")
	f.credit(t, wallet, f.token, "5")
	f.credit(t, other, f.native, "3")
	sweep := f.move(t, f.db, "sweep", f.native, wallet, nil)
	f.credit(t, wallet, f.native, "7")
	owed := func() string {
		t.Helper()
		var rows []string
		if err := f.db.Raw(`
			SELECT CASE credit.deposit_wallet_id WHEN ? THEN 'wallet' ELSE 'other' END || ' ' ||
			       CASE credit.chain_asset_id WHEN ? THEN 'native' ELSE 'token' END || ' ' || trim_scale(effect.amount)
			  FROM unswept_deposit_credits AS credit JOIN chain_effects AS effect ON effect.id = credit.chain_effect_id
			 ORDER BY 1`, wallet, f.native).Scan(&rows).Error; err != nil {
			t.Fatal(err)
		}
		return strings.Join(rows, ", ")
	}
	if got := owed(); got != "other native 3, wallet native 25, wallet native 7, wallet token 5" {
		t.Fatalf("premise: owed %s, want every credit", got)
	}
	f.landSweep(t, sweep, "confirmed", "")
	if got := owed(); got != "other native 3, wallet native 7, wallet token 5" {
		t.Fatalf("once the sweep confirmed: owed %s, want all but the credit it was planned over", got)
	}
	testutil.CheckCustodyTotals(t, f.db)
}
