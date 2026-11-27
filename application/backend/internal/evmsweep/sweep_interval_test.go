package evmsweep

import (
	"context"
	"testing"

	"fiatless/internal/models"

	"github.com/google/uuid"
)

// SWEEP-INTERVAL: auto sweep opens a pass for an asset only once its newest pass started the network's interval ago;
// Sweep now ignores it, a changed interval applies at the next tick, and none set keeps the lane's own tick.
func TestTheNetworksIntervalHoldsAutoSweepBackAndSweepNowPastIt(t *testing.T) {
	t.Parallel()
	f := newNewsFixture(t, newsNetworks(t)[1], "0.000001")
	ctx := context.Background()
	networks := f.blockchainID
	candidates := func(manual bool) int {
		t.Helper()
		found, err := sweepSessionCandidates(ctx, f.planner.db, []uuid.UUID{networks},
			[]models.AssetStandard{models.AssetStandardNative}, f.planner.balanceSkipQuietPeriod, manual)
		if err != nil {
			t.Fatal(err)
		}
		return len(found)
	}
	pace := func(minutes any) {
		t.Helper()
		if err := f.db.Exec(`
			INSERT INTO chain_sweep_switches (blockchain_id, enabled, interval_minutes, changed_by, change_reason)
			VALUES (?, true, ?, 'interval-test', 'pace')
			ON CONFLICT (blockchain_id) DO UPDATE SET interval_minutes = EXCLUDED.interval_minutes`,
			networks, minutes).Error; err != nil {
			t.Fatalf("set the interval to %v: %v", minutes, err)
		}
	}

	sessionID, _ := f.plan(t)
	f.skip(t, sessionID, string(models.EVMSweepNativePlanOutcomeZeroBalance))
	// The newest pass started half an hour ago; a completed one is immutable, so it is aged first.
	if err := f.db.Exec(`
		UPDATE evm_sweep_sessions
		   SET planning_cutoff_at = planning_cutoff_at - interval '30 minutes',
		       created_at = created_at - interval '30 minutes'
		 WHERE id = ?`, sessionID).Error; err != nil {
		t.Fatalf("age the newest pass: %v", err)
	}
	if completed, err := f.planner.CompleteFinishedSessions(ctx, []uuid.UUID{networks}); err != nil || completed != 1 {
		t.Fatalf("complete the pass: %d, %v", completed, err)
	}
	if got := candidates(false); got != 1 {
		t.Fatalf("with no interval, auto sweep opens %d passes, want 1: today's tick", got)
	}
	pace(60)
	if got := candidates(false); got != 0 {
		t.Fatalf("an hour's interval over a pass 30 minutes old opens %d, want it held", got)
	}
	if got := candidates(true); got != 1 {
		t.Fatalf("Sweep now under the interval opens %d, want 1: a person asked", got)
	}
	pace(20)
	if got := candidates(false); got != 1 {
		t.Fatalf("a 20-minute interval over a pass 30 minutes old opens %d, want 1 at the next tick", got)
	}
	pace(nil)
	if got := candidates(false); got != 1 {
		t.Fatalf("a cleared interval opens %d, want 1", got)
	}

	// Used before Fiatless: never a candidate, whatever the pace.
	if err := f.db.Exec(`
		UPDATE deposit_wallets
		   SET history_sync_status = 'failed', history_sync_completed_at = NULL,
		       history_sync_failure_code = 'history_address_used_before',
		       history_sync_failure_message = 'Used before Fiatless', history_sync_failure_retryable = false
		 WHERE id = ?`, f.depositID).Error; err != nil {
		t.Fatal(err)
	}
	if got := candidates(true); got != 0 {
		t.Fatalf("a wallet used before Fiatless opens %d passes, want none", got)
	}
}
