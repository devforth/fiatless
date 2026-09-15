package evmsweep

import (
	"context"
	"errors"
	"fiatless/internal/testutil"
	"fmt"
	"github.com/jackc/pgx/v5/pgconn"
	"strings"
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
// # The proof
//
// Since version 30 protect_evm_sweep_leg_execution reads this family's
// sidecar: solana_sweep_transaction_intents.last_valid_block_height, a BLOCK
// HEIGHT, against the height of the newest canonical block the scanner has
// committed (chain_blocks.metadata->>'block_height', written by the Solana
// source; chain_sync_checkpoints positions are slots, and slots skip). Until
// that block is behind us the trigger refuses the exit outright, whatever the
// selector believes. Since version 28 the exit also runs for the other proof, a
// leg rejected BEFORE its send; a refused send is not that, the bytes reached
// the cluster, so only the horizon can end it.
func TestASolanaRefusedSendIsReleasedByTheExpiryExit(t *testing.T) {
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

	var horizon uint64
	if err := fixture.db.Raw(`
		SELECT last_valid_block_height FROM solana_sweep_transaction_intents
		 WHERE blockchain_id = ?
	`, fixture.blockchainID).Scan(&horizon).Error; err != nil || horizon == 0 {
		t.Fatalf("read the blockhash horizon: horizon=%d err=%v", horizon, err)
	}
	executionID := fixture.text(t, `
		SELECT id::text FROM evm_sweep_leg_executions WHERE blockchain_id = ? AND status = 'reconciliation_required'
	`, fixture.blockchainID)

	// Before the horizon has passed nothing may end the leg: not the exit, and
	// not a direct write either. The scanner has the horizon's own height.
	fixture.advanceChain(t, horizon)
	if err := fixture.worker.TerminaliseExpired(ctx); err != nil {
		t.Fatalf("the exit before the horizon: %v", err)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_fee_reservations WHERE blockchain_id = ? AND status = 'active'
	`, fixture.blockchainID); got != 1 {
		t.Fatal("the exit released the hold before the blockhash horizon had passed")
	}
	requireSweepRefusal(t, fixture.db.Exec(`
		UPDATE evm_sweep_leg_executions SET status = 'expired_unsent', updated_at = clock_timestamp() WHERE id = ?
	`, executionID).Error, "55000", "horizon")

	// The blockhash horizon passes and the scanner commits a block beyond it
	// without the hash.
	fixture.advanceChain(t, horizon+1)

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

// TestASolanaLaneRunsTheExitAndAnIdleTickIsNil: the exit is scheduled on a
// Solana lane since version 28 (a leg rejected before its send is provably
// unsent anywhere), and an idle tick -- nothing eligible -- is not an error.
func TestASolanaLaneRunsTheExitAndAnIdleTickIsNil(t *testing.T) {
	fixture := newSolanaSweepFixture(t, models.AssetStandardNative, true)
	if err := fixture.worker.TerminaliseExpired(context.Background()); err != nil {
		t.Fatalf("TerminaliseExpired on an idle Solana lane = %v, want nil", err)
	}
	scheduled := false
	for _, task := range fixture.worker.Tasks(SolanaSweepTaskConfig{}) {
		if task.Name == "canonical-solana-sweep-expiry" {
			scheduled = true
		}
	}
	if !scheduled {
		t.Fatal("a Solana lane no longer schedules the exit that releases a leg rejected before send")
	}
}

// advanceChain commits the next slot as a canonical block carrying the given
// cluster block height, and points the checkpoint at it, the way the Solana
// source and the scanner do: the durable evidence the horizon proof reads.
func (f *solanaSweepFixture) advanceChain(t *testing.T, height uint64) {
	t.Helper()
	position := f.scalar(t, `
		SELECT next_position FROM chain_sync_checkpoints WHERE blockchain_id = ? AND stream = ?
	`, f.blockchainID, SolanaProfile.CheckpointStream)
	blockID := uuid.New()
	blockHash := "0x" + strings.Repeat("5a", 31) + fmt.Sprintf("%02x", position%256)
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, metadata, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, now(), 'canonical', 'finalized',
		          jsonb_build_object('block_height', ?::bigint), now(), now())`,
		blockID, f.blockchainID, position, blockHash, "0x"+strings.Repeat("5b", 32), height)
	testutil.MustExec(t, f.db, `
		UPDATE chain_sync_checkpoints
		   SET version = version + 1, next_position = ?, last_block_id = ?,
		       last_block_hash = ?, observed_position = ?, observed_hash = ?,
		       node_heads_observed_at = now(), last_successful_scan_at = now(),
		       updated_at = now()
		 WHERE blockchain_id = ? AND stream = ?`,
		position+1, blockID, blockHash, position, blockHash,
		f.blockchainID, SolanaProfile.CheckpointStream)
}

// requireSweepRefusal asserts WHICH database refusal fired: the SQLSTATE and a
// word of the message. "some error" would pass on a typo or a missing row.
func requireSweepRefusal(t *testing.T, err error, sqlState, word string) {
	t.Helper()
	var databaseError *pgconn.PgError
	if !errors.As(err, &databaseError) {
		t.Fatalf("error = %v, want a database refusal %s mentioning %q", err, sqlState, word)
	}
	if databaseError.Code != sqlState || !strings.Contains(databaseError.Message, word) {
		t.Fatalf("refusal = %s %q, want %s mentioning %q", databaseError.Code, databaseError.Message, sqlState, word)
	}
}
