package testutil

import (
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// MoveCheckpoint is a successful scan's write: the stream's checkpoint at the canonical block at position, healthy.
func MoveCheckpoint(t *testing.T, db *gorm.DB, blockchainID uuid.UUID, stream string, position int64) {
	t.Helper()
	MustExec(t, db, `
		UPDATE chain_sync_checkpoints AS checkpoint
		   SET version = checkpoint.version + 1, next_position = block.position + 1,
		       last_block_id = block.id, last_block_hash = block.block_hash,
		       observed_position = block.position, observed_hash = block.block_hash,
		       node_heads_observed_at = now(), last_successful_scan_at = now(),
		       scanner_stale = false, scanner_lag = 0, halted_at = NULL, halt_reason = NULL,
		       last_error = NULL, updated_at = now()
		  FROM chain_blocks AS block
		 WHERE block.blockchain_id = checkpoint.blockchain_id AND block.position = ?
		   AND block.status = 'canonical'
		   AND checkpoint.blockchain_id = ? AND checkpoint.stream = ?`,
		position, blockchainID, stream)
	var next int64
	if err := db.Raw(`
		SELECT next_position FROM chain_sync_checkpoints WHERE blockchain_id = ? AND stream = ?`,
		blockchainID, stream).Scan(&next).Error; err != nil || next != position+1 {
		t.Fatalf("the %s checkpoint did not move to block %d: next_position=%d err=%v", stream, position, next, err)
	}
}

// BuryCheckpointBlock moves the checkpoint to a block `depth` positions above the one it points at, stamped
// as that one is: only its depth changes. The positions between stay empty for fixtures that fill them later.
func BuryCheckpointBlock(t *testing.T, db *gorm.DB, blockchainID uuid.UUID, stream string, depth int64) {
	t.Helper()
	var tip int64
	if err := db.Raw(`
		SELECT next_position - 1 FROM chain_sync_checkpoints WHERE blockchain_id = ? AND stream = ?`,
		blockchainID, stream).Scan(&tip).Error; err != nil {
		t.Fatalf("read the %s checkpoint: %v", stream, err)
	}
	// A canonical block a fixture already wrote there becomes the tip as it is.
	MustExec(t, db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, created_at, updated_at
		) SELECT gen_random_uuid(), buried.blockchain_id, buried.position + ?,
		         lpad(to_hex(buried.position + ?), 64, '0'), buried.block_hash,
		         buried.block_time, 'canonical', now(), now()
		    FROM chain_blocks AS buried
		   WHERE buried.blockchain_id = ? AND buried.position = ? AND buried.status = 'canonical'
		     AND NOT EXISTS (
		         SELECT 1 FROM chain_blocks AS taken
		          WHERE taken.blockchain_id = buried.blockchain_id
		            AND taken.position = buried.position + ?
		            AND taken.status = 'canonical')`,
		depth, depth, blockchainID, tip, depth)
	MoveCheckpoint(t, db, blockchainID, stream, tip+depth)
}

// HealthyCheckpoint is the health a successful scan step writes (SQL assignments).
const HealthyCheckpoint = `scanner_stale = false, scanner_lag = 0, halted_at = NULL, halt_reason = NULL, last_error = NULL`

// UnhealthyCheckpoints are checkpoint states (SQL assignments) no absence proof may read past;
// the first two are what the scanner writes.
var UnhealthyCheckpoints = []struct{ Name, Set string }{
	{"halted on a reorg deeper than it may rewind", `
		halted_at = clock_timestamp(), halt_reason = 'reorg_depth_exceeded',
		last_error = 'reorg_depth_exceeded', scanner_stale = true, scanner_lag = NULL`},
	{"fenced while it investigates a reorg", `
		scanner_stale = true, scanner_lag = NULL, last_error = 'reorg_projection_pending'`},
	{"halted", `halted_at = clock_timestamp(), halt_reason = 'reorg_depth_exceeded'`},
	{"stale", `scanner_stale = true`},
	{"failing", `last_error = 'read_head_failed'`},
}

// FallBehindAtReservation puts the scanner past any count inside each payout reservation, after the lane's own gate
// and before the reservation guard re-reads the checkpoint.
func FallBehindAtReservation(t *testing.T, db *gorm.DB) (stop func()) {
	t.Helper()
	return setCheckpointBefore(t, db, "withdrawal_reservations", "scanner_lag = 1000000")
}

// GoStaleAtSigning makes the scanner stale inside each signature's insert, after the holds and before the signing guard
// asks whether an earlier send may land.
func GoStaleAtSigning(t *testing.T, db *gorm.DB) (stop func()) {
	t.Helper()
	return setCheckpointBefore(t, db, "signed_transaction_intents", "scanner_stale = true")
}

// Sets the network's checkpoints before each insert into the table and its guards: triggers fire in name order.
func setCheckpointBefore(t *testing.T, db *gorm.DB, table, set string) (stop func()) {
	t.Helper()
	MustExec(t, db, `
		CREATE FUNCTION test_set_checkpoint() RETURNS trigger
		LANGUAGE plpgsql SECURITY DEFINER SET search_path = public AS $$
		BEGIN
			UPDATE chain_sync_checkpoints SET `+set+`, updated_at = clock_timestamp()
			 WHERE blockchain_id = NEW.blockchain_id;
			RETURN NEW;
		END $$`)
	MustExec(t, db, `
		CREATE TRIGGER a_test_set_checkpoint BEFORE INSERT ON `+table+`
		FOR EACH ROW EXECUTE FUNCTION test_set_checkpoint()`)
	return func() { MustExec(t, db, `DROP TRIGGER a_test_set_checkpoint ON `+table) }
}

// ReorgAsThePayoutFails has a reorg take the payout's transaction each time a lane ends the payout as failed on it: at
// the commit, right before the guard of a payout's end reads it (triggers fire in name order).
func ReorgAsThePayoutFails(t *testing.T, db *gorm.DB, payout uuid.UUID) (stop func()) {
	t.Helper()
	MustExec(t, db, `
		CREATE FUNCTION test_reorg_the_failure() RETURNS trigger
		LANGUAGE plpgsql SECURITY DEFINER SET search_path = public AS $$
		BEGIN
			UPDATE chain_transactions
			   SET state = 'reverted', inclusion_block_id = NULL, inclusion_position = NULL, inclusion_block_hash = NULL,
			       current_confirmation_count = 0, remaining_confirmation_count = required_confirmation_count,
			       progress_percent = 0, required_position = NULL, processed_position = NULL, scanner_stale = true,
			       reverted_at = clock_timestamp(), confirmation_calculated_at = clock_timestamp(),
			       updated_at = clock_timestamp()
			 WHERE id = NEW.chain_transaction_id;
			RETURN NULL;
		END $$`)
	MustExec(t, db, `
		CREATE CONSTRAINT TRIGGER a_test_reorg_the_failure AFTER UPDATE ON withdrawals DEFERRABLE INITIALLY DEFERRED
		FOR EACH ROW WHEN (NEW.id = '`+payout.String()+`' AND NEW.status = 'failed')
		EXECUTE FUNCTION test_reorg_the_failure()`)
	return func() { MustExec(t, db, `DROP TRIGGER a_test_reorg_the_failure ON withdrawals`) }
}

func SetCheckpoint(t *testing.T, db *gorm.DB, blockchainID uuid.UUID, stream, set string) {
	t.Helper()
	MustExec(t, db, `
		UPDATE chain_sync_checkpoints SET `+set+`, updated_at = clock_timestamp()
		 WHERE blockchain_id = ? AND stream = ?`, blockchainID, stream)
}

// Another replica claims the scanner's checkpoint the moment a step returns its lease.
func ReplicaClaimsReturnedLease(t *testing.T, db *gorm.DB) {
	t.Helper()
	MustExec(t, db, `
		CREATE FUNCTION public.another_replica_claims() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
		    UPDATE public.chain_sync_checkpoints
		       SET lease_owner = 'replica-b', lease_acquired_at = clock_timestamp(),
		           lease_expires_at = clock_timestamp() + interval '1 minute'
		     WHERE id = NEW.id;
		    RETURN NULL;
		END $$`)
	MustExec(t, db, `
		CREATE TRIGGER another_replica_claims AFTER UPDATE OF lease_owner ON public.chain_sync_checkpoints
		FOR EACH ROW WHEN (OLD.lease_owner IS NOT NULL AND NEW.lease_owner IS NULL)
		EXECUTE FUNCTION public.another_replica_claims()`)
}
