package evmsweep

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// tronExpiredUnsentCandidateWindow bounds the pool one expiry tick draws from.
const tronExpiredUnsentCandidateWindow = 20

// The skip and release reason codes are pinned by the schema, so a released
// hold is always traceable to the proof that justified it.
const (
	tronExpiredUnsentSkipReason    = "expired_unsent"
	tronExpiredUnsentReleaseReason = "expired_without_inclusion"
	// tronExpiredUnsentParkReason marks a leg the expiry lane selected but
	// could not terminalise: the selector and the trigger disagree about it.
	tronExpiredUnsentParkReason = "expiry_proof_refused"
)

// ErrNoExpiredUnsentExecution reports that nothing is eligible for the exit.
var ErrNoExpiredUnsentExecution = errors.New("no expired-unsent sweep execution")

// TerminaliseExpiredUnsent releases one sweep whose signed bytes provably
// cannot be included, TRX or TRC-20. On Tron the expiration is inside the
// signed bytes, so its passing without inclusion is a definitive no-send
// proof; protect_evm_sweep_leg_execution enforces it, and this function only
// writes the rows in an order the schema accepts. Left active, the hold
// understates the project's balance and blocks the asset's next session.
// A two-leg TRC-20 plan shares one hold: releasing it after the top-up settled
// loses nothing, because the settled spend is an immutable
// evm_sweep_fee_settlements row. The exit fires only for the last live leg on
// the hold, and the execution goes first because the item's skip is gated on it.
func (s *ExecutionStore) TerminaliseExpiredUnsent(
	ctx context.Context,
	owner string,
	blockchainIDs []uuid.UUID,
) (uuid.UUID, error) {
	owner = strings.TrimSpace(owner)
	if s == nil || s.db == nil || ctx == nil || owner == "" ||
		len(owner) > 255 || len(blockchainIDs) == 0 {
		return uuid.Nil, errors.New("invalid expired-unsent terminalisation request")
	}

	var executionID, itemID, blockchainID uuid.UUID
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		candidate, err := claimExpiredUnsentCandidate(tx, blockchainIDs)
		if err != nil {
			return err
		}
		executionID = candidate.ExecutionID
		itemID, blockchainID = candidate.ItemID, candidate.BlockchainID

		// 1. The execution. ck_evm_sweep_leg_executions_lease requires all three
		// lease columns NULL off 'signing'; the fence, attempt count and last
		// attempt time must not move on a status change.
		result := tx.Exec(`
			UPDATE evm_sweep_leg_executions
			   SET status = 'expired_unsent',
			       lease_owner = NULL,
			       lease_acquired_at = NULL,
			       lease_expires_at = NULL,
			       updated_at = clock_timestamp()
			 WHERE id = ? AND blockchain_id = ? AND status = ?
		`, candidate.ExecutionID, candidate.BlockchainID, candidate.Status)
		if result.Error != nil {
			return fmt.Errorf("terminalise expired-unsent execution: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrExecutionConflict
		}

		// 2. The allocation. broadcast_at stays as it is: whether the bytes
		// reached a node is real information either way.
		result = tx.Exec(`
			UPDATE evm_sweep_nonce_allocations
			   SET status = 'expired_unsent',
			       terminal_at = clock_timestamp(),
			       updated_at = clock_timestamp()
			 WHERE evm_sweep_leg_execution_id = ? AND blockchain_id = ?
			   AND nonce IS NULL AND terminal_at IS NULL
		`, candidate.ExecutionID, candidate.BlockchainID)
		if result.Error != nil {
			return fmt.Errorf("terminalise expired-unsent allocation: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrExecutionConflict
		}

		// 3. The item. Legal only now, and only with this reason code.
		result = tx.Exec(`
			UPDATE evm_sweep_items
			   SET status = 'skipped', skip_reason_code = ?,
			       updated_at = clock_timestamp()
			 WHERE id = ? AND blockchain_id = ? AND status = 'reserved'
		`, tronExpiredUnsentSkipReason, candidate.ItemID, candidate.BlockchainID)
		if result.Error != nil {
			return fmt.Errorf("skip the expired-unsent item: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrExecutionConflict
		}

		// 4. The hold: the money comes back, and the reason code records why.
		result = tx.Exec(`
			UPDATE evm_sweep_fee_reservations
			   SET status = 'released',
			       release_reason_code = ?,
			       released_by = ?,
			       terminal_at = clock_timestamp(),
			       updated_at = clock_timestamp()
			 WHERE id = ? AND evm_sweep_item_id = ? AND status = 'active'
		`, tronExpiredUnsentReleaseReason, owner,
			candidate.FeeReservationID, candidate.ItemID)
		if result.Error != nil {
			return fmt.Errorf("release the expired-unsent fee hold: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrExecutionConflict
		}
		return nil
	})
	if err != nil {
		normalized := normalizeExecutionError(err)
		if errors.Is(normalized, ErrExecutionConflict) && executionID != uuid.Nil {
			return executionID, s.parkUnterminalisableExpiry(
				ctx, executionID, itemID, blockchainID, normalized,
			)
		}
		return uuid.Nil, normalized
	}
	return executionID, nil
}

// parkUnterminalisableExpiry is the exit's own exit. A refusal means the
// selector and the trigger disagree about this row, and retrying would pick
// the same row every tick while every other expired hold waits behind it. One
// refusal parks it as operator_attention, which the parent-consistency barrier
// admits beside a reserved item and an active hold; no money moves. It runs in
// its own transaction (the failed one is rolled back) and returns the original
// conflict, since the park is survival, not success.
func (s *ExecutionStore) parkUnterminalisableExpiry(
	ctx context.Context,
	executionID, itemID, blockchainID uuid.UUID,
	cause error,
) error {
	result := s.db.WithContext(ctx).Exec(`
		UPDATE evm_sweep_leg_executions
		   SET status = 'operator_attention',
		       attention_reason_code = ?,
		       attention_requested_at = clock_timestamp(),
		       lease_owner = NULL,
		       lease_acquired_at = NULL,
		       lease_expires_at = NULL,
		       updated_at = clock_timestamp()
		 WHERE id = ? AND evm_sweep_item_id = ? AND blockchain_id = ?
		   AND status IN ('signing','broadcast','reconciliation_required')
	`, tronExpiredUnsentParkReason, executionID, itemID, blockchainID)
	if result.Error != nil {
		return fmt.Errorf(
			"park the unterminalisable expired-unsent sweep %s (%w): %w",
			executionID, cause, result.Error,
		)
	}
	if result.RowsAffected != 1 {
		return fmt.Errorf(
			"the unterminalisable expired-unsent sweep %s could not be parked: %w",
			executionID, cause,
		)
	}
	return cause
}

type expiredUnsentCandidate struct {
	ExecutionID      uuid.UUID `gorm:"column:execution_id"`
	ItemID           uuid.UUID `gorm:"column:item_id"`
	BlockchainID     uuid.UUID `gorm:"column:blockchain_id"`
	FeeReservationID uuid.UUID `gorm:"column:fee_reservation_id"`
	Status           string    `gorm:"column:status"`
}

// claimExpiredUnsentCandidate locks one execution whose bytes provably expired
// unsent. The predicate mirrors tronoutbound's resolveDead and is repeated here
// rather than left to the trigger because a worker offering a refused exit
// would spin on it; the trigger stays the authority.
func claimExpiredUnsentCandidate(
	tx *gorm.DB,
	blockchainIDs []uuid.UUID,
) (expiredUnsentCandidate, error) {
	// A window, not LIMIT 1: a strict expiration order starves the lane on one
	// row the trigger refuses.
	//
	// ponytail: bounds the blast radius, does not quarantine the row. A durable
	// per-execution attempt counter is the real fix and needs a schema change.
	var candidates []expiredUnsentCandidate
	result := tx.Raw(expiredUnsentCandidateSQL(),
		blockchainIDs, TronProfile.CheckpointStream,
		tronExpiredUnsentCandidateWindow).Scan(&candidates)
	if result.Error != nil {
		return expiredUnsentCandidate{}, fmt.Errorf(
			"select an expired-unsent sweep execution: %w", result.Error,
		)
	}
	if result.RowsAffected == 0 || len(candidates) == 0 {
		return expiredUnsentCandidate{}, ErrNoExpiredUnsentExecution
	}
	candidate := candidates[0]
	if len(candidates) > 1 {
		// Spread across ticks by the database clock's microseconds.
		var offset int64
		if err := tx.Raw(
			`SELECT (EXTRACT(MICROSECONDS FROM clock_timestamp())::bigint % ?)`,
			int64(len(candidates)),
		).Scan(&offset).Error; err == nil && offset >= 0 &&
			offset < int64(len(candidates)) {
			candidate = candidates[offset]
		}
	}
	if candidate.ExecutionID == uuid.Nil {
		return expiredUnsentCandidate{}, ErrNoExpiredUnsentExecution
	}
	if candidate.ItemID == uuid.Nil || candidate.FeeReservationID == uuid.Nil ||
		candidate.BlockchainID == uuid.Nil {
		return expiredUnsentCandidate{}, ErrExecutionConflict
	}
	return candidate, nil
}

// expiredUnsentCandidateSQL is the selector, hoisted so a test can read it:
// "nothing eligible" is this exit's ordinary answer, so a wrong join reads as
// a healthy lane with no expired holds.
func expiredUnsentCandidateSQL() string {
	return `
		SELECT execution.id AS execution_id,
		       execution.evm_sweep_item_id AS item_id,
		       execution.blockchain_id,
		       execution.fee_reservation_id,
		       execution.status
		  FROM evm_sweep_leg_executions AS execution
		  JOIN evm_sweep_nonce_allocations AS allocation
		    ON allocation.evm_sweep_leg_execution_id = execution.id
		   AND allocation.blockchain_id = execution.blockchain_id
		   AND allocation.nonce IS NULL
		  JOIN evm_sweep_signed_transaction_intents AS intent
		    ON intent.evm_sweep_nonce_allocation_id = allocation.id
		   AND intent.protocol = 'tron'
		  JOIN tron_sweep_transaction_intents AS sidecar
		    ON sidecar.signed_transaction_intent_id = intent.id
		  JOIN evm_sweep_items AS item
		    ON item.id = execution.evm_sweep_item_id
		   AND item.status = 'reserved'
		  JOIN evm_sweep_fee_reservations AS reservation
		    ON reservation.id = execution.fee_reservation_id
		   AND reservation.status = 'active'
		 WHERE execution.blockchain_id IN ?
		   AND execution.status IN ('signing','broadcast','reconciliation_required')
		   -- THE LAST LEG ON THIS HOLD, whichever family it belongs to.
		   --
		   -- The four writes below mark the ITEM skipped and release the WHOLE
		   -- fee hold, which ends the plan. That is only true if nothing else on
		   -- the plan is still live: a sibling leg mid-flight would be
		   -- terminalised out from under itself, and the parent consistency
		   -- barrier would refuse the commit anyway, so the worker would retry
		   -- the same row forever and never reach a hold it could release.
		   --
		   -- 'settled' is the only accepted sibling state. A settled leg's spend
		   -- is already immutable in evm_sweep_fee_settlements and its own arm of
		   -- the parent barrier admits the skipped item beside it (migration 81);
		   -- anything else -- queued, signing, broadcast, parked -- is either
		   -- still moving or already a human's problem.
		   AND NOT EXISTS (
		       SELECT 1
		         FROM evm_sweep_leg_executions AS sibling
		        WHERE sibling.fee_reservation_id = execution.fee_reservation_id
		          AND sibling.id <> execution.id
		          AND sibling.status <> 'settled'
		   )
		   -- The expiration has passed: the definitive no-send proof.
		   AND sidecar.expiration <= clock_timestamp()
		   -- Nothing in flight whose outcome this transaction does not own.
		   AND NOT EXISTS (
		       SELECT 1
		         FROM evm_sweep_broadcast_attempts AS attempt
		        WHERE attempt.signed_transaction_intent_id = intent.id
		          AND attempt.status = 'started'
		   )
		   -- And the chain does not already hold it. Expiration proves nothing can
		   -- be included FROM NOW ON; it says nothing about a block that already
		   -- included it before the deadline.
		   AND NOT EXISTS (
		       SELECT 1
		         FROM chain_transactions AS chain_transaction
		        WHERE chain_transaction.blockchain_id = execution.blockchain_id
		          AND chain_transaction.tx_hash = sidecar.transaction_hash
		          AND chain_transaction.state <> 'reverted'
		   )
		   -- THE ABSENCE ABOVE IS ONLY EVIDENCE IF OUR OWN SCANNER IS CURRENT.
		   --
		   -- chain_transactions is written by canonical ingestion. A halted or
		   -- stalled scanner has no record of ANYTHING landing, so a sweep that
		   -- really was mined looks un-mined, this exit fires, and the fee hold is
		   -- released for money that actually left the deposit address. That is
		   -- the one direction this exit must never get wrong: a stuck hold
		   -- understates a balance, a wrongly released one overstates it.
		   --
		   -- The scan must also have SUCCEEDED AFTER the expiration passed. A
		   -- healthy scanner that last ran before the deadline could not yet have
		   -- seen an inclusion that happened just before it.
		   AND EXISTS (
		       SELECT 1
		         FROM chain_sync_checkpoints AS checkpoint
		        WHERE checkpoint.blockchain_id = execution.blockchain_id
		          AND checkpoint.stream = ?
		          AND checkpoint.scanner_stale IS FALSE
		          AND checkpoint.scanner_lag = 0
		          AND checkpoint.halted_at IS NULL
		          AND checkpoint.halt_reason IS NULL
		          AND checkpoint.last_error IS NULL
		          AND checkpoint.last_successful_scan_at IS NOT NULL
		          AND checkpoint.last_successful_scan_at > sidecar.expiration
		   )
		 ORDER BY sidecar.expiration, execution.id
		 FOR UPDATE OF execution SKIP LOCKED
		 LIMIT ?
	`
}
