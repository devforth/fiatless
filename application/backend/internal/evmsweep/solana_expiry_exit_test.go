package evmsweep

import (
	"context"
	"encoding/hex"
	"errors"
	"fiatless/internal/testutil"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	solanaruntime "fiatless/internal/chainsync/solana/runtime"
	"fiatless/internal/models"
	"fiatless/internal/solanaoutbound"

	"github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
)

// Past last_valid_block_height (a height, not a slot) without the signature, the exit releases the hold.
func TestASolanaRefusedSendIsReleasedByTheExpiryExit(t *testing.T) {
	t.Parallel()
	fixture := newSolanaSweepFixture(t, models.AssetStandardNative, true)
	ctx := context.Background()
	networks := []uuid.UUID{fixture.blockchainID}

	fixture.broadcaster.echoOwnSignature = false
	fixture.broadcaster.outcome = solanaoutbound.SendRejected
	fixture.sweepToReservation(t)
	if err := fixture.worker.ProcessNext(ctx); !errors.Is(err, ErrInitialBroadcastAmbiguous) {
		t.Fatalf("a refused Solana send = %v, want %v", err, ErrInitialBroadcastAmbiguous)
	}

	// Precondition: the production wedge (ambiguous leg, active hold, a session that cannot close).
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

	// Up to the deepest rewind past the block after the horizon nothing may end the leg, neither the exit nor a direct
	// write: the scanner may still replace that block (version 154).
	fixture.advanceChain(t, horizon+solanaruntime.MaxReorgDepthCeiling)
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

	fixture.advanceChain(t, horizon+1+solanaruntime.MaxReorgDepthCeiling)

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

	// Releasing the hold lets the next round open a new session for the asset.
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

func TestASolanaLaneRunsTheExitAndAnIdleTickIsNil(t *testing.T) {
	t.Parallel()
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

// advanceChain commits the next slot as a canonical block at the given block height and moves the checkpoint to it.
func (f *solanaSweepFixture) advanceChain(t *testing.T, height uint64) {
	t.Helper()
	f.scanBlock(t, "", height)
}

// The scanner reads its next block, of blockhash (base58; empty, a generated one) at height, as its newest.
func (f *solanaSweepFixture) scanBlock(t *testing.T, blockhash string, height uint64) {
	t.Helper()
	position := f.scalar(t, `
		SELECT next_position FROM chain_sync_checkpoints WHERE blockchain_id = ? AND stream = ?
	`, f.blockchainID, SolanaProfile.CheckpointStream)
	blockID := uuid.New()
	blockHash := "0x" + strings.Repeat("5a", 31) + fmt.Sprintf("%02x", position%256)
	if blockhash != "" {
		raw := solana.MustHashFromBase58(blockhash)
		blockHash = "0x" + hex.EncodeToString(raw[:])
	}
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

// requireSweepRefusal pins which refusal fired: "some error" would pass on a typo or a missing row.
func requireSweepRefusal(t *testing.T, err error, sqlState, word string) {
	t.Helper()
	var databaseError *pgconn.PgError
	if !errors.As(err, &databaseError) {
		t.Fatalf("error = %v, want a database refusal %s mentioning %q", err, sqlState, word)
	}
	if databaseError.Code != sqlState ||
		!strings.Contains(databaseError.Message, word) && databaseError.ConstraintName != word {
		t.Fatalf("refusal = %s %q, want %s mentioning %q", databaseError.Code, databaseError.Message, sqlState, word)
	}
}
