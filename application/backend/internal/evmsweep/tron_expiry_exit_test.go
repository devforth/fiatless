package evmsweep

import (
	"fmt"
	"testing"
	"time"

	chaintron "fiatless/internal/chainsync/tron"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Tron's expiry proof is the scanned chain's clock: a block stamped past the expiration, never the wall clock.

func TestATronSentLegExpiresOnChainTimeNotTheWallClock(t *testing.T) {
	t.Parallel()
	f := newTronSweepFixture(t)
	f.sendAmbiguously(t)
	executionID := f.tronExecution(t)
	if f.scalar(t, `
		SELECT count(*) FROM tron_sweep_transaction_intents
		 WHERE blockchain_id = ? AND expiration > clock_timestamp()`, f.blockchainID) != 1 {
		t.Fatal("the wall clock has already passed the expiration, so this proves nothing about chain time")
	}

	// A block stamped AT the expiration: the next block may still carry the bytes.
	f.advanceTronChain(t, "0")
	runLaneTask(t, f.laneTasks(), "expiry")
	requireLeg(t, f.core(), "reconciliation_required", "active")
	requireSweepRefusal(t, f.expireDirectly(executionID), "55000", "expiration the scanner has not passed")

	// One block later the chain has passed it, half an hour before the wall clock does.
	f.advanceTronChain(t, "1 millisecond")
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		schemaOwner := f.executions.db
		f.executions.db = runtime
		defer func() { f.executions.db = schemaOwner }()
		runLaneTask(t, f.laneTasks(), "expiry")
	})
	requireLeg(t, f.core(), "expired_unsent", "released")
	if got := f.scalar(t, `
		SELECT count(*) FROM evm_sweep_fee_reservations AS reservation
		  JOIN evm_sweep_items AS item ON item.id = reservation.evm_sweep_item_id
		 WHERE reservation.blockchain_id = ?
		   AND reservation.release_reason_code = 'expired_without_inclusion'
		   AND item.status = 'skipped' AND item.skip_reason_code = 'expired_unsent'`,
		f.blockchainID); got != 1 {
		t.Fatal("the hold was not released for the expiration with its item skipped")
	}
}

// The wall clock is past the expiration and the scanner reports healthy, but its newest block is not.
func TestAStaleTronScannerProvesNoExpiry(t *testing.T) {
	window := tronSweepExpirationWindow
	tronSweepExpirationWindow = time.Second
	t.Cleanup(func() { tronSweepExpirationWindow = window })
	f := newTronSweepFixture(t)
	f.sendAmbiguously(t)
	executionID := f.tronExecution(t)

	testutil.MustExec(t, f.db, `
		SELECT pg_sleep(GREATEST(EXTRACT(EPOCH FROM expiration - clock_timestamp()) + 0.05, 0)::double precision)
		  FROM tron_sweep_transaction_intents WHERE blockchain_id = ?`, f.blockchainID)
	testutil.MustExec(t, f.db, `
		UPDATE chain_sync_checkpoints
		   SET scanner_stale = false, scanner_lag = 0, last_error = NULL,
		       last_successful_scan_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE blockchain_id = ? AND stream = ?`, f.blockchainID, TronProfile.CheckpointStream)
	if f.scalar(t, `
		SELECT count(*)
		  FROM tron_sweep_transaction_intents AS sidecar
		  JOIN chain_sync_checkpoints AS checkpoint
		    ON checkpoint.blockchain_id = sidecar.blockchain_id AND checkpoint.stream = ?
		  JOIN chain_blocks AS block ON block.id = checkpoint.last_block_id
		 WHERE sidecar.blockchain_id = ?
		   AND sidecar.expiration < clock_timestamp()
		   AND block.block_time < sidecar.expiration
		   AND checkpoint.last_successful_scan_at > sidecar.expiration`,
		TronProfile.CheckpointStream, f.blockchainID) != 1 {
		t.Fatal("the fixture is not a healthy-looking scanner behind the expiration")
	}

	runLaneTask(t, f.laneTasks(), "expiry")
	requireLeg(t, f.core(), "reconciliation_required", "active")
	requireSweepRefusal(t, f.expireDirectly(executionID), "55000", "expiration the scanner has not passed")
}

// A block past the expiration proves nothing once the chain holds the bytes: that leg is adopted instead.
func TestALandedTronLegIsAdoptedNotExpired(t *testing.T) {
	t.Parallel()
	f := newTronSweepFixture(t)
	hash := f.sendAmbiguously(t)
	executionID := f.tronExecution(t)
	f.observeOutcome(t, hash, 100_000, true)
	f.advanceTronChain(t, "1 millisecond")

	runLaneTask(t, f.laneTasks(), "expiry")
	requireLeg(t, f.core(), "reconciliation_required", "active")
	requireSweepRefusal(t, f.expireDirectly(executionID), "55000", "already on the chain")

	runLaneTask(t, f.laneTasks(), "reconciliation")
	requireLeg(t, f.core(), "broadcast", "active")
}

// A block past the expiration proves nothing while the scanner could still rewind it: the bytes could land on the new branch.
func TestATronExpiryWaitsUntilItsBlockIsBelowTheRewindDepth(t *testing.T) {
	t.Parallel()
	f := newTronSweepFixture(t)
	f.sendAmbiguously(t)
	executionID := f.tronExecution(t)

	f.commitTronBlock(t, "1 millisecond")
	f.buryTronChain(t, chaintron.AbsenceProofDepth-1)
	runLaneTask(t, f.laneTasks(), "expiry")
	requireLeg(t, f.core(), "reconciliation_required", "active")
	requireSweepRefusal(t, f.expireDirectly(executionID), "55000", "expiration the scanner has not passed")

	f.buryTronChain(t, 1)
	runLaneTask(t, f.laneTasks(), "expiry")
	requireLeg(t, f.core(), "expired_unsent", "released")
}

// A halted or fenced scanner may be about to orphan the very block the proof reads.
func TestAnUnhealthyTronScannerProvesNoExpiry(t *testing.T) {
	t.Parallel()
	for _, state := range testutil.UnhealthyCheckpoints {
		t.Run(state.Name, func(t *testing.T) {
			f := newTronSweepFixture(t)
			f.sendAmbiguously(t)
			executionID := f.tronExecution(t)
			f.advanceTronChain(t, "1 millisecond")
			testutil.SetCheckpoint(t, f.db, f.blockchainID, TronProfile.CheckpointStream, state.Set)

			runLaneTask(t, f.laneTasks(), "expiry")
			requireLeg(t, f.core(), "reconciliation_required", "active")
			requireSweepRefusal(t, f.expireDirectly(executionID), "55000", "expiration the scanner has not passed")

			// The control: the scanner's next successful step makes the same chain a proof.
			f.buryTronChain(t, 1)
			runLaneTask(t, f.laneTasks(), "expiry")
			requireLeg(t, f.core(), "expired_unsent", "released")
		})
	}
}

func (f *tronSweepFixture) tronExecution(t *testing.T) uuid.UUID {
	t.Helper()
	return uuid.MustParse(f.text(t, `
		SELECT id::text FROM evm_sweep_leg_executions WHERE blockchain_id = ?`, f.blockchainID))
}

func (f *tronSweepFixture) expireDirectly(executionID uuid.UUID) error {
	return f.db.Exec(`
		UPDATE evm_sweep_leg_executions SET status = 'expired_unsent', updated_at = clock_timestamp()
		 WHERE id = ?`, executionID).Error
}

// advanceTronChain commits a block stamped at the sidecar's expiration plus offset, then buries it past the rewind depth.
func (f *tronSweepFixture) advanceTronChain(t *testing.T, offset string) {
	t.Helper()
	f.commitTronBlock(t, offset)
	f.buryTronChain(t, chaintron.AbsenceProofDepth)
}

// commitTronBlock commits the next block, stamped at the sidecar's expiration plus offset, as the scanner does.
func (f *tronSweepFixture) commitTronBlock(t *testing.T, offset string) {
	t.Helper()
	position := f.scalar(t, `
		SELECT next_position FROM chain_sync_checkpoints WHERE blockchain_id = ? AND stream = ?
	`, f.blockchainID, TronProfile.CheckpointStream)
	blockHash := f.seed.blockHash(t, fmt.Sprintf("%02x", 0x40+position%64))
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, created_at, updated_at
		) SELECT ?, ?, ?, ?, ?, sidecar.expiration + CAST(? AS interval),
		         'canonical', 'finalized', now(), now()
		    FROM tron_sweep_transaction_intents AS sidecar WHERE sidecar.blockchain_id = ?`,
		uuid.New(), f.blockchainID, position, blockHash, f.seed.blockHash(t, "3c"), offset, f.blockchainID)
	testutil.MoveCheckpoint(t, f.db, f.blockchainID, TronProfile.CheckpointStream, position)
}

func (f *tronSweepFixture) buryTronChain(t *testing.T, blocks int64) {
	t.Helper()
	testutil.BuryCheckpointBlock(t, f.db, f.blockchainID, TronProfile.CheckpointStream, blocks)
}
