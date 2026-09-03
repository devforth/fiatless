package evmsweep

import (
	"context"
	"errors"
	"testing"

	"fiatless/internal/models"
	"fiatless/internal/solanaoutbound"

	"github.com/google/uuid"
)

// TestASolanaRefusedSendIsReleasedByTheExpiryExit is the acceptance test for
// docs/V1-SIMPLIFICATION-BRIEF.md section 5 P1 item 11, and it is SKIPPED
// because the exit it demands cannot exist under migrations 1-10.
//
// # What it would prove
//
// A Solana consolidation whose send the cluster refused (an expired blockhash,
// a preflight failure) is recorded ambiguous -- correctly, because "already
// processed" is one of the refusal shapes -- and then has no way out: the fee
// hold stays active, protect_evm_sweep_session_pre_sign_lifecycle refuses to
// complete the session over an active hold, uq_evm_sweep_sessions_active_asset
// refuses a second session, and the asset is never swept again on that cluster
// while every tick reports no work. Once the blockhash horizon has passed and
// the scanner has seen every block up to it without the hash, the bytes can
// never be included, and the expiry exit should release the hold, skip the item
// and let the next round re-plan the address.
//
// # Why it is skipped, and what unblocks it
//
// protect_evm_sweep_leg_execution (migration 8) proves a no-send from ONE
// table: it reads tron_sweep_transaction_intents by name and refuses
// `expired_unsent` with SQLSTATE 23503 ("expiring a sweep intent unsent
// requires its protocol expiration record") for any intent without a row there.
// A Solana intent's proof lives in solana_sweep_transaction_intents
// (last_valid_block_height, a BLOCK HEIGHT), and no column in the frozen schema
// holds an observed cluster block height to compare it against --
// chain_sync_checkpoints positions are slots, and slots skip. So the fix is a
// migration: teach the trigger this family's proof and give it a durable,
// scanner-backed block height to read. Every other terminal a signed leg can
// reach (`operator_attention`) keeps the hold active, and the one skip arm that
// releases a hold without an expiry proof pins the reason code
// `preparation_attempts_exhausted`, which would be a lie here.
//
// Until then chainSweepWorker.TerminaliseExpired answers
// ErrExpiryProofUnavailable on this lane, and sweepTasks does not schedule it.
func TestASolanaRefusedSendIsReleasedByTheExpiryExit(t *testing.T) {
	t.Skip("blocked on the frozen schema: protect_evm_sweep_leg_execution " +
		"(migration 8) proves a no-send only from " +
		"tron_sweep_transaction_intents.expiration; a Solana leg needs the " +
		"trigger to read solana_sweep_transaction_intents.last_valid_block_height " +
		"against a durably recorded cluster block height, which no column holds")

	fixture := newSolanaSweepFixture(t, models.AssetStandardNative, true)
	ctx := context.Background()
	networks := []uuid.UUID{fixture.blockchainID}

	// The cluster refuses the bytes and reports no signature.
	fixture.broadcaster.echoOwnSignature = false
	fixture.broadcaster.outcome = solanaoutbound.SendRejected
	fixture.sweepToReservation(t)
	if err := fixture.worker.ProcessNext(ctx); !errors.Is(err, ErrInitialBroadcastAmbiguous) {
		t.Fatalf("a refused Solana send = %v, want %v", err, ErrInitialBroadcastAmbiguous)
	}

	// THE WEDGE, exactly as production produces it. Without all three of these
	// the assertions after the exit prove nothing.
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_leg_executions
		 WHERE blockchain_id = ? AND status = 'reconciliation_required'
	`, fixture.blockchainID); got != 1 {
		t.Fatalf("refused send left %d executions in reconciliation_required, want 1", got)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_fee_reservations
		 WHERE blockchain_id = ? AND status = 'active'
	`, fixture.blockchainID); got != 1 {
		t.Fatalf("refused send left %d active holds, want 1", got)
	}
	if _, err := fixture.store.CompleteFinishedSessions(ctx, networks); err != nil {
		t.Fatalf("complete finished sessions: %v", err)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_sessions WHERE id = ? AND completed_at IS NOT NULL
	`, fixture.sessionID); got != 0 {
		t.Fatal("the session closed over an active hold; the wedge is not the one under test")
	}

	// The blockhash horizon passes and the scanner sees every block up to it
	// without the hash. The durable form of this evidence is what the migration
	// has to add; the stub cluster is where the production lane would read it.
	var horizon uint64
	if err := fixture.db.Raw(`
		SELECT last_valid_block_height FROM solana_sweep_transaction_intents
		 WHERE blockchain_id = ?
	`, fixture.blockchainID).Scan(&horizon).Error; err != nil || horizon == 0 {
		t.Fatalf("read the blockhash horizon: horizon=%d err=%v", horizon, err)
	}
	fixture.node.window.CurrentHeight = horizon + 1

	// THE EXIT.
	if err := fixture.worker.TerminaliseExpired(ctx); err != nil {
		t.Fatalf("terminalise the refused Solana consolidation: %v", err)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_fee_reservations
		 WHERE blockchain_id = ? AND status = 'released'
		   AND release_reason_code = 'expired_without_inclusion'
	`, fixture.blockchainID); got != 1 {
		t.Fatal("the fee hold was not released, so the project's available balance " +
			"stays understated and the asset is never swept again on this cluster")
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_items
		 WHERE blockchain_id = ? AND chain_asset_id = ? AND status = 'skipped'
		   AND skip_reason_code = 'expired_unsent'
	`, fixture.blockchainID, fixture.sweptAsset); got != 1 {
		t.Fatal("the item did not leave the lane skipped")
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_leg_executions
		 WHERE blockchain_id = ? AND status = 'expired_unsent'
	`, fixture.blockchainID); got != 1 {
		t.Fatal("the execution is not terminal")
	}

	// And the round runs again: the old session closes and a new one opens for
	// the same asset, which is the whole point of releasing the hold.
	if err := fixture.worker.QueueSessions(ctx); err != nil {
		t.Fatalf("queue the next Solana round: %v", err)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_sessions WHERE id = ? AND completed_at IS NOT NULL
	`, fixture.sessionID); got != 1 {
		t.Fatal("the wedged session never closed after its hold was released")
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_sessions
		 WHERE blockchain_id = ? AND chain_asset_id = ? AND id <> ?
		   AND completed_at IS NULL
	`, fixture.blockchainID, fixture.sweptAsset, fixture.sessionID); got != 1 {
		t.Fatal("no new session opened for the asset after the hold was released")
	}
}

// TestALaneWithoutAnExpiryProofSaysSo is the live half: a Solana lane must not
// pretend to have an exit it lacks. A silent nil here would read exactly like
// "nothing to release", and that is the failure mode this package keeps
// re-learning (a lane that claims no work looks like a lane with no work).
func TestALaneWithoutAnExpiryProofSaysSo(t *testing.T) {
	fixture := newSolanaSweepFixture(t, models.AssetStandardNative, true)
	if err := fixture.worker.TerminaliseExpired(context.Background()); !errors.Is(
		err, ErrExpiryProofUnavailable,
	) {
		t.Fatalf("TerminaliseExpired on a Solana lane = %v, want %v",
			err, ErrExpiryProofUnavailable)
	}
	for _, task := range fixture.worker.Tasks(SolanaSweepTaskConfig{
		SessionPollInterval: 1, PlanningPollInterval: 1, ReservePollInterval: 1,
		BroadcastPollInterval: 1, SettlementPollInterval: 1, RecoveryPollInterval: 1,
	}) {
		if task.Name == "canonical-solana-sweep-expiry" {
			t.Fatal("a Solana lane scheduled an expiry loop the trigger would " +
				"refuse on every tick, parking each candidate as expiry_proof_refused")
		}
	}
}
