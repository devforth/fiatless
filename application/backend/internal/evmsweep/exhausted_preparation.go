package evmsweep

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// One shared reason code: the attention code on the execution is the proof,
// the skip code on the item is what the trigger demands beside it, and the
// release code on the hold keeps the released money traceable to it.
const (
	exhaustedPreparationAttentionCode = "preparation_attempts_exhausted"
	exhaustedPreparationSkipReason    = "preparation_attempts_exhausted"
	exhaustedPreparationReleaseReason = "preparation_attempts_exhausted"
)

// exhaustedPreparationCandidateWindow bounds the pool one tick draws from;
// LIMIT 1 on a strict order starves the lane on a row the trigger refuses.
const exhaustedPreparationCandidateWindow = 20

// ErrNoExhaustedPreparation reports that nothing is eligible for this exit.
var ErrNoExhaustedPreparation = errors.New("no exhausted-preparation sweep execution")

// TerminaliseExhaustedPreparation gives an EVM sweep leg that can never be
// prepared (attempts exhausted, provably unsigned) a terminal state and
// releases its fee hold. Left active, the hold understates the project's
// balance and keeps the address in active_evm_address_lanes, so every asset on
// it defers with ErrAddressLaneBusy forever, indistinguishable from contention.
// Releasing loses nothing: a settled top-up's spend is its own fee posting,
// tied to the hold by an immutable evm_sweep_fee_settlements row. The item is
// skipped, not cancelled, so the next round re-plans the already-funded address.
// The item trigger admits the skip only beside an execution already in
// 'operator_attention' with this code, which forces the write order below.
func TerminaliseExhaustedPreparation(
	ctx context.Context,
	db *gorm.DB,
	owner string,
	blockchainIDs []uuid.UUID,
) (uuid.UUID, error) {
	owner = strings.TrimSpace(owner)
	if db == nil || ctx == nil || owner == "" ||
		len(owner) > 255 || len(blockchainIDs) == 0 {
		return uuid.Nil, errors.New("invalid exhausted-preparation terminalisation request")
	}

	var executionID uuid.UUID
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		candidate, err := claimExhaustedPreparationCandidate(tx, blockchainIDs)
		if err != nil {
			return err
		}
		executionID = candidate.ExecutionID

		// 1. The execution. ck_evm_sweep_leg_executions_lease requires all three
		// lease columns NULL off 'signing'; the fence, attempt count and last
		// attempt time must not move on a status change.
		result := tx.Exec(`
			UPDATE evm_sweep_leg_executions
			   SET status = 'operator_attention',
			       attention_reason_code = ?,
			       attention_requested_at = clock_timestamp(),
			       lease_owner = NULL,
			       lease_acquired_at = NULL,
			       lease_expires_at = NULL,
			       updated_at = clock_timestamp()
			 WHERE id = ? AND blockchain_id = ? AND status = 'signing'
		`, exhaustedPreparationAttentionCode,
			candidate.ExecutionID, candidate.BlockchainID)
		if result.Error != nil {
			return fmt.Errorf("fail the exhausted-preparation execution: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrExecutionConflict
		}

		// 2. The item. Legal only now, and only with this reason code.
		result = tx.Exec(`
			UPDATE evm_sweep_items
			   SET status = 'skipped', skip_reason_code = ?,
			       updated_at = clock_timestamp()
			 WHERE id = ? AND blockchain_id = ? AND status = 'reserved'
		`, exhaustedPreparationSkipReason, candidate.ItemID, candidate.BlockchainID)
		if result.Error != nil {
			return fmt.Errorf("skip the exhausted-preparation item: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrExecutionConflict
		}

		// 3. The hold: the money comes back, traceable by the reason code.
		result = tx.Exec(`
			UPDATE evm_sweep_fee_reservations
			   SET status = 'released',
			       release_reason_code = ?,
			       released_by = ?,
			       terminal_at = clock_timestamp(),
			       updated_at = clock_timestamp()
			 WHERE id = ? AND evm_sweep_item_id = ? AND status = 'active'
		`, exhaustedPreparationReleaseReason, owner,
			candidate.FeeReservationID, candidate.ItemID)
		if result.Error != nil {
			return fmt.Errorf("release the exhausted-preparation fee hold: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrExecutionConflict
		}
		return nil
	})
	if err != nil {
		return uuid.Nil, normalizeExecutionError(err)
	}
	return executionID, nil
}

type exhaustedPreparationCandidate struct {
	ExecutionID      uuid.UUID `gorm:"column:execution_id"`
	ItemID           uuid.UUID `gorm:"column:item_id"`
	BlockchainID     uuid.UUID `gorm:"column:blockchain_id"`
	FeeReservationID uuid.UUID `gorm:"column:fee_reservation_id"`
}

// claimExhaustedPreparationCandidate locks one leg execution that has spent
// its preparation budget. It selects only rows the trigger will accept, since a
// worker offering a refused exit would spin on it; the trigger stays the
// authority and a disagreement releases nothing.
func claimExhaustedPreparationCandidate(
	tx *gorm.DB,
	blockchainIDs []uuid.UUID,
) (exhaustedPreparationCandidate, error) {
	var candidates []exhaustedPreparationCandidate
	result := tx.Raw(exhaustedPreparationCandidateSQL(),
		blockchainIDs, exhaustedPreparationCandidateWindow).Scan(&candidates)
	if result.Error != nil {
		return exhaustedPreparationCandidate{}, fmt.Errorf(
			"select an exhausted-preparation sweep execution: %w", result.Error,
		)
	}
	if result.RowsAffected == 0 || len(candidates) == 0 {
		return exhaustedPreparationCandidate{}, ErrNoExhaustedPreparation
	}
	candidate := candidates[0]
	if candidate.ExecutionID == uuid.Nil {
		return exhaustedPreparationCandidate{}, ErrNoExhaustedPreparation
	}
	if candidate.ItemID == uuid.Nil || candidate.FeeReservationID == uuid.Nil ||
		candidate.BlockchainID == uuid.Nil {
		return exhaustedPreparationCandidate{}, ErrExecutionConflict
	}
	return candidate, nil
}

// exhaustedPreparationCandidateSQL is the selector, hoisted so a test can read
// it: "nothing eligible" is this exit's ordinary answer, so a wrong join reads
// as a healthy lane. The last clause fires only when every other leg on the
// hold has settled, so nothing in flight is terminalised around.
func exhaustedPreparationCandidateSQL() string {
	return `
		SELECT execution.id AS execution_id,
		       execution.evm_sweep_item_id AS item_id,
		       execution.blockchain_id,
		       execution.fee_reservation_id
		  FROM evm_sweep_leg_executions AS execution
		  JOIN evm_sweep_items AS item
		    ON item.id = execution.evm_sweep_item_id
		   AND item.blockchain_id = execution.blockchain_id
		  JOIN evm_sweep_fee_reservations AS reservation
		    ON reservation.id = execution.fee_reservation_id
		   AND reservation.evm_sweep_item_id = item.id
		 WHERE execution.blockchain_id IN ?
		   AND execution.status = 'signing'
		   AND execution.attempt_count >= execution.max_attempts
		   AND execution.lease_expires_at <= clock_timestamp()
		   -- Provably unsigned, exactly as ClaimPreparation's own reclaim arm
		   -- requires. Anything committed is a different problem with a different
		   -- exit, and terminalising it here would abandon real bytes.
		   AND NOT EXISTS (
		       SELECT 1 FROM evm_sweep_nonce_allocations AS allocation
		        WHERE allocation.evm_sweep_leg_execution_id = execution.id
		   )
		   AND NOT EXISTS (
		       SELECT 1 FROM evm_sweep_signed_transaction_intents AS intent
		        WHERE intent.evm_sweep_leg_execution_id = execution.id
		   )
		   AND NOT EXISTS (
		       SELECT 1 FROM evm_sweep_broadcast_attempts AS attempt
		        WHERE attempt.evm_sweep_leg_execution_id = execution.id
		   )
		   AND NOT EXISTS (
		       SELECT 1 FROM evm_sweep_reconciliation_cases AS reconciliation
		        WHERE reconciliation.evm_sweep_leg_execution_id = execution.id
		   )
		   AND item.status = 'reserved'
		   AND reservation.status = 'active'
		   AND NOT EXISTS (
		       SELECT 1
		         FROM evm_sweep_leg_executions AS sibling
		        WHERE sibling.fee_reservation_id = execution.fee_reservation_id
		          AND sibling.id <> execution.id
		          AND sibling.status <> 'settled'
		   )
		 ORDER BY execution.updated_at, execution.id
		 FOR UPDATE OF execution, item, reservation SKIP LOCKED
		 LIMIT ?
	`
}
