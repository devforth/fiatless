package evmsweep

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"

	"fiatless/internal/applog"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// All three stay equal: the item trigger admits the skip only beside this attention code.
const (
	exhaustedPreparationAttentionCode = "preparation_attempts_exhausted"
	exhaustedPreparationSkipReason    = "preparation_attempts_exhausted"
	exhaustedPreparationReleaseReason = "preparation_attempts_exhausted"
)

const exhaustedPreparationCandidateWindow = 20

var ErrNoExhaustedPreparation = errors.New("no exhausted-preparation sweep execution")

// Skipped, not cancelled, so the next round re-plans the already-funded address.
// Write order matters: the item trigger admits the skip only after the execution is in operator_attention.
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

		// Lease columns must be NULL off 'signing'; the fence and attempt counters must not move.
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
		if err := requireOneRow(
			result, "fail the exhausted-preparation execution", ErrExecutionConflict,
		); err != nil {
			return err
		}

		result = tx.Exec(`
			UPDATE evm_sweep_items
			   SET status = 'skipped', skip_reason_code = ?,
			       updated_at = clock_timestamp()
			 WHERE id = ? AND blockchain_id = ? AND status = 'reserved'
		`, exhaustedPreparationSkipReason, candidate.ItemID, candidate.BlockchainID)
		if err := requireOneRow(
			result, "skip the exhausted-preparation item", ErrExecutionConflict,
		); err != nil {
			return err
		}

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
		return requireOneRow(
			result, "release the exhausted-preparation fee hold", ErrExecutionConflict,
		)
	})
	if err != nil {
		return uuid.Nil, normalizeExecutionError(err)
	}
	return executionID, nil
}

// All three stay equal, as the item trigger pins them; version 96 admits them only while nothing was ever signed.
const unsignedPlanCode = "plan_expired_unsigned"

// Stale evidence ends an unsigned plan at once, and so does a top-up's second miss, which would hold the treasury.
func endsUnsignedPlan(lease PreparationLease, cause error) bool {
	return errors.Is(cause, ErrStalePlanEvidence) || (lease.Kind == "gas_top_up" && lease.AttemptCount > 1)
}

// A token leg behind its top-up waiting the fee out is named, not failed: its claim is spent, one of the leg's, and
// past them the next session plans the wallet again.
func waitsOutTheFee(err error, lease PreparationLease) bool {
	if !errors.Is(err, ErrTokenLegAboveItsCeiling) {
		return false
	}
	applog.L().Info("a sweep's token leg waits unsigned: today's fee is past its plan's ceiling; it signs once the "+
		"fee is back within it, or its claims run out and the next session plans the wallet again "+
		"(DepositsNotSwept in docs/runbooks/lane-backlog-alerts.md)", "namespace", lease.Namespace,
		"network_id", lease.BlockchainID, "item_id", lease.ItemID, "claim", lease.AttemptCount)
	return true
}

func missedClaim(
	ctx context.Context, release func(context.Context, PreparationLease) error, lease PreparationLease, cause error,
) error {
	if !endsUnsignedPlan(lease, cause) {
		return cause
	}
	releaseContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), sweepWorkerPersistenceMargin)
	defer cancel()
	if err := release(releaseContext, lease); err != nil {
		return errors.Join(cause, err)
	}
	return cause
}

// Fenced by the claim, so a signed or reclaimed leg is left alone; the next session plans the wallet again.
func (s *ExecutionStore) ReleaseUnsignedPlan(ctx context.Context, lease PreparationLease) error {
	if s == nil || s.db == nil || ctx == nil || !validPreparationLease(lease) {
		return errors.New("invalid unsigned sweep plan release")
	}
	return normalizeExecutionError(s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// ClaimPreparation's lock order: session, item, then the execution.
		if _, err := lockReservationSessionForItem(tx, lease.ItemID); err != nil {
			return err
		}
		var parked struct {
			FeeReservationID uuid.UUID `gorm:"column:fee_reservation_id"`
		}
		result := tx.Raw(`
			UPDATE evm_sweep_leg_executions AS execution
			   SET status = 'operator_attention', attention_reason_code = ?,
			       attention_requested_at = clock_timestamp(),
			       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
			       updated_at = clock_timestamp()
			 WHERE execution.id = ? AND execution.blockchain_id = ? AND execution.evm_sweep_item_id = ?
			   AND execution.lease_owner = ? AND execution.lease_fencing_token = ?
			   AND NOT EXISTS (
			       SELECT 1 FROM evm_sweep_nonce_allocations AS allocation
			        WHERE allocation.evm_sweep_leg_execution_id = execution.id)
			   AND NOT EXISTS (
			       SELECT 1 FROM evm_sweep_signed_transaction_intents AS intent
			        WHERE intent.evm_sweep_leg_execution_id = execution.id)
			RETURNING execution.fee_reservation_id
		`, unsignedPlanCode, lease.ExecutionID, lease.BlockchainID, lease.ItemID,
			lease.Owner, lease.FencingToken).Scan(&parked)
		if result.Error != nil {
			return fmt.Errorf("park the unsigned sweep leg: %w", result.Error)
		}
		if result.RowsAffected == 0 {
			return nil
		}
		result = tx.Exec(`
			UPDATE evm_sweep_items
			   SET status = 'skipped', skip_reason_code = ?, updated_at = clock_timestamp()
			 WHERE id = ? AND blockchain_id = ? AND status = 'reserved'
		`, unsignedPlanCode, lease.ItemID, lease.BlockchainID)
		if err := requireOneRow(result, "skip the unsigned sweep plan's item", ErrExecutionConflict); err != nil {
			return err
		}
		result = tx.Exec(`
			UPDATE evm_sweep_fee_reservations
			   SET status = 'released', release_reason_code = ?, released_by = ?,
			       terminal_at = clock_timestamp(), updated_at = clock_timestamp()
			 WHERE id = ? AND evm_sweep_item_id = ? AND status = 'active'
		`, unsignedPlanCode, lease.Owner, parked.FeeReservationID, lease.ItemID)
		return requireOneRow(result, "release the unsigned sweep plan's fee hold", ErrExecutionConflict)
	}))
}

type exhaustedPreparationCandidate struct {
	ExecutionID      uuid.UUID `gorm:"column:execution_id"`
	ItemID           uuid.UUID `gorm:"column:item_id"`
	BlockchainID     uuid.UUID `gorm:"column:blockchain_id"`
	FeeReservationID uuid.UUID `gorm:"column:fee_reservation_id"`
}

// Select only rows the trigger will accept, or the worker spins on a refused exit.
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
	candidate := pickExhaustedCandidate(candidates)
	if candidate.ExecutionID == uuid.Nil {
		return exhaustedPreparationCandidate{}, ErrNoExhaustedPreparation
	}
	if candidate.ItemID == uuid.Nil || candidate.FeeReservationID == uuid.Nil ||
		candidate.BlockchainID == uuid.Nil {
		return exhaustedPreparationCandidate{}, ErrExecutionConflict
	}
	return candidate, nil
}

// pickExhaustedCandidate is random within the window, so a row the trigger
// refuses cannot block the rows behind it.
func pickExhaustedCandidate(candidates []exhaustedPreparationCandidate) exhaustedPreparationCandidate {
	return candidates[rand.IntN(len(candidates))]
}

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
