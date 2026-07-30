package evmsweep

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The three reason codes migration 112 pins. They are deliberately the same
// string: the failure code on the execution is the proof, the skip code on the
// item is what the trigger demands beside that proof, and the release code on the
// hold is what makes the released money traceable to it. Migration 71's rule is
// that a released hold must always be traceable to the proof that justified it,
// and one shared vocabulary is the cheapest way to keep that true.
const (
	exhaustedPreparationAttentionCode = "preparation_attempts_exhausted"
	exhaustedPreparationSkipReason    = "preparation_attempts_exhausted"
	exhaustedPreparationReleaseReason = "preparation_attempts_exhausted"
)

// exhaustedPreparationCandidateWindow bounds the pool one tick draws from, for
// the reason the expired-unsent exit does: LIMIT 1 on a strict order starves the
// lane on a single row the trigger will not accept.
const exhaustedPreparationCandidateWindow = 20

// ErrNoExhaustedPreparation reports that nothing is eligible for this exit.
var ErrNoExhaustedPreparation = errors.New("no exhausted-preparation sweep execution")

// TerminaliseExhaustedPreparation gives an EVM sweep leg that can never be
// prepared a terminal state, and gives its fee hold back.
//
// # What this exists to prevent
//
// Before migration 112 an EVM sweep fee reservation could leave 'active' only by
// SUCCEEDING. Settlement consumes it; Tron's expired-unsent exit releases it but
// is Tron-only and unportable, because its proof reads an expiration from inside
// the signed bytes and an EVM transaction has none; and CancelBeforeSign releases
// it but has no production caller and is by contract unavailable once anything is
// signed.
//
// So a leg that could never be prepared held its reservation forever. That is not
// merely a stuck row. An active hold feeds the customer's available-balance
// projection and the outbound solvency gate, so the balance stays understated and
// the headroom stays consumed. Worse, active_evm_address_lanes unions active sweep
// reservations and validate_new_evm_sweep_fee_reservation refuses a new
// reservation whenever that view names the address — so the ADDRESS became
// unsweepable for every asset, deferred with ErrAddressLaneBusy on every tick,
// forever, which looks exactly like ordinary contention.
//
// # How a leg becomes unpreparable
//
// The reachable case needs no clawback token and no reorg. A two-leg ERC-20 plan's
// token leg cannot be claimed until its gas top-up has CONFIRMED, and preparation
// then re-checks the plan's pinned ConfirmationPolicyID, ConfirmationPolicyVersion
// and CheckpointVersion against a fresh observation
// (validateDependentTokenLegEvidence). An operator bumping the confirmation policy
// inside that multi-minute window invalidates every FUTURE observation too, so the
// leg burns its preparation attempts and stops being claimable, with the
// treasury's gas already delivered into the deposit wallet and spent.
//
// # Why releasing the hold is not a loss
//
// A hold is a reservation, not the money: available balance is
// posted_balance - held_balance. What the settled top-up really spent is its
// network-fee posting, tied to this hold by an immutable evm_sweep_fee_settlements
// row, and releasing the reservation touches neither. It credits the project for
// nothing it did not still have — the same reasoning the Tron exit records for its
// own two-leg case.
//
// # Why the item is skipped rather than cancelled
//
// Skipping reopens the address lane, so the next round re-enrols the same wallet
// and plans afresh against today's policy — and because the top-up already funded
// the address, that plan needs no second top-up. The recovery is the ordinary lane
// rather than an operator, which is what "terminalize safely and re-plan" has to
// mean if the money is to move at all.
//
// # Why the wedged state is 'signing', not 'queued'
//
// ClaimPreparation moves an execution to 'signing' when it claims it, and a failed
// PrepareSignedAttempt leaves it there with its lease released. Its own reclaim arm
// takes it back once the lease expires and it is provably unsigned, burning one
// attempt each time — so the terminal wedge is 'signing' at the attempt ceiling.
// protect_evm_sweep_leg_execution permits 'signing' -> 'operator_attention' and
// REFUSES 'signing' -> 'failed', which is also the better outcome: a human should
// know the treasury spent gas on a sweep that then could not proceed.
//
// The unsigned clauses in the selector are copied from that reclaim arm on purpose.
// Anything committed is a different problem with a different exit, and
// terminalising it here would abandon real signed bytes.
//
// # The order is forced
//
// Migration 112 gates the item's transition on its execution ALREADY being failed
// with the pinned code, so the execution goes first. The parent and reservation
// barriers are deferred and see only the final state.
//
//  1. execution   -> operator_attention, with the pinned attention code and lease
//     columns NULLed
//  2. item        -> skipped, with the pinned skip reason
//  3. reservation -> released, with the pinned release reason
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

		// 1. The execution. All three lease columns must go NULL in the same
		// statement — ck_evm_sweep_leg_executions_lease requires that for any
		// status other than 'signing'. attempt_count, last_attempt_at and the
		// fencing token are deliberately NOT touched: the lifecycle guard forbids
		// moving them on a status change, and they are the evidence of how many
		// times this leg was worked, which is the whole justification for the exit.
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

		// 3. The hold. This is the money coming back, and the reason code is what
		// ties it to the proof above.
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

// claimExhaustedPreparationCandidate finds one leg execution that has spent its
// preparation budget and can never be claimed again, and locks it.
//
// It selects only rows the trigger will accept, for the practical reason the
// expired-unsent selector gives: the trigger REFUSES a bad exit, but a worker that
// offered one would spin on a row it can never terminalise. The trigger remains
// the authority — if the two disagree the write fails and nothing is released,
// which is the safe direction.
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

// exhaustedPreparationCandidateSQL is the selector, hoisted so a test can read the
// exact predicate the store issues.
//
// "Nothing eligible" is this exit's ordinary answer, so a wrong join here reads as
// a healthy lane with no wedged holds while every wedged hold sits active forever.
// That is why the predicate is worth stating once and asserting against.
//
// The last clause is the narrowing the Tron exit also applies: fire only when every
// OTHER leg on this hold has already settled, so the exhausted leg is the last one
// and nothing still in flight is being terminalised around it. For the case this
// exists for — a token leg whose gas top-up settled — that is exactly true.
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
