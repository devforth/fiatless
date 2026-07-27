package evmsweep

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// tronExpiredUnsentSkipReason and tronExpiredUnsentReleaseReason are pinned by
// the schema, not chosen here.
//
// protect_evm_sweep_item_pre_sign_lifecycle (migration 38) requires the first
// exactly, and ck_evm_sweep_fee_reservations_lifecycle (migration 36) admits the
// second as one of two release codes. Both exist so a released hold is always
// traceable to the proof that justified releasing it.
// tronExpiredUnsentCandidateWindow bounds the pool one expiry tick draws from.
const tronExpiredUnsentCandidateWindow = 20

const (
	tronExpiredUnsentSkipReason    = "expired_unsent"
	tronExpiredUnsentReleaseReason = "expired_without_inclusion"
)

// ErrNoExpiredUnsentExecution reports that nothing is eligible for the exit.
var ErrNoExpiredUnsentExecution = errors.New("no expired-unsent sweep execution")

// TerminaliseExpiredUnsent releases one NATIVE sweep whose signed bytes provably
// cannot be included.
//
// # TRC-20 is deliberately out of scope
//
// A two-leg TRC-20 plan shares ONE fee hold across its gas top-up and its token
// transfer. If the token leg expires unsent after the top-up settled, part of
// that hold has really been spent -- the treasury funded the source -- and part
// has not. Releasing the whole hold, which is what the writes below do, would
// credit the project for money that already left. Splitting it correctly is an
// accounting decision with its own schema needs, not something to improvise
// here, so the candidate query excludes ERC-20-plan executions outright and a
// TRC-20 sweep that expires unsent currently holds its reservation until an
// operator intervenes. That is the conservative direction: a stuck hold
// understates a balance, whereas a wrong release overstates it.
//
// # What this exists to prevent
//
// A Tron sweep signs, broadcasts, and is never included. Its fee reservation stays
// `active` — and that hold feeds both the customer's available-balance projection
// and the outbound solvency gate, so leaving it there permanently understates a
// project's balance and permanently shrinks what it may withdraw. This is the only
// path that releases it.
//
// # Why it is safe
//
// It is safe for exactly one reason: on Tron the expiration is INSIDE the signed
// bytes, so the expiration passing without inclusion is a definitive proof those
// bytes can never be included. The four-clause proof is enforced by
// protect_evm_sweep_leg_execution, not here — this function's job is to write the
// four rows in an order the schema accepts, and to let the database refuse if the
// proof does not hold.
//
// # The order is forced
//
// The item's transition is gated on its execution ALREADY being expired_unsent
// (migration 38), so the execution must be terminalised first. The parent and
// reservation barriers are DEFERRABLE INITIALLY DEFERRED and see only the final
// state, so no other ordering constraint applies:
//
//  1. execution   -> expired_unsent, and all three lease columns NULLed
//  2. allocation  -> expired_unsent
//  3. item        -> skipped, with the pinned reason code
//  4. reservation -> released, with the pinned release code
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

	var executionID uuid.UUID
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		candidate, err := claimExpiredUnsentCandidate(tx, blockchainIDs)
		if err != nil {
			return err
		}
		executionID = candidate.ExecutionID

		// 1. The execution. All three lease columns must go NULL in the same
		// statement: ck_evm_sweep_leg_executions_lease requires that for any
		// status other than 'signing'. The fencing token, attempt count and last
		// attempt time are deliberately NOT touched — the lifecycle guard's
		// status-change branch forbids moving them, and they are the evidence of
		// how many times this leg was worked.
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

		// 2. The allocation. Its lifecycle CHECK requires signed_at present and
		// terminal_at present for this status; broadcast_at is left as it is,
		// because whether the bytes ever reached a node is real information either
		// way and the expiration is what makes the outcome certain.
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

		// 4. The hold. This is the money: the reserved fee goes back to the
		// project, and the reason code records why.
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
		return uuid.Nil, normalizeExecutionError(err)
	}
	return executionID, nil
}

type expiredUnsentCandidate struct {
	ExecutionID      uuid.UUID `gorm:"column:execution_id"`
	ItemID           uuid.UUID `gorm:"column:item_id"`
	BlockchainID     uuid.UUID `gorm:"column:blockchain_id"`
	FeeReservationID uuid.UUID `gorm:"column:fee_reservation_id"`
	Status           string    `gorm:"column:status"`
}

// claimExpiredUnsentCandidate finds one execution whose bytes provably expired
// unsent, and locks it.
//
// The predicate mirrors tronoutbound's resolveDead, because it is the same proof:
// the expiration has passed, no attempt is still in flight, and the chain does not
// already hold the transaction. It is repeated here rather than trusted to the
// trigger for a practical reason -- the trigger REFUSES a bad exit, but a worker
// that offered one would spin on a row it can never terminalise. This selects only
// rows the trigger will accept.
//
// The trigger remains the authority. If these two ever disagree, the write fails
// and nothing is released, which is the safe direction.
func claimExpiredUnsentCandidate(
	tx *gorm.DB,
	blockchainIDs []uuid.UUID,
) (expiredUnsentCandidate, error) {
	// A WINDOW, not a single row. `LIMIT 1` on a strict expiration order starves
	// the lane on one row the trigger will not accept: the worker reclaims the
	// same candidate every tick and no other expired hold is ever released.
	// Taking the oldest few and picking one bounds that to roughly one tick in N.
	//
	// ponytail: bounds the blast radius, does not quarantine the row. A durable
	// per-execution attempt counter is the real fix and needs a schema change.
	var candidates []expiredUnsentCandidate
	result := tx.Raw(`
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
		   -- NATIVE PLANS ONLY, deliberately.
		   --
		   -- The four writes below mark the ITEM skipped and release the WHOLE
		   -- fee hold. On a two-leg TRC-20 plan that is wrong in a way no code
		   -- here can paper over: the hold covers both legs, and if the gas
		   -- top-up already settled then part of it has genuinely been spent
		   -- while the token leg's part has not. Releasing all of it credits the
		   -- project for money that left the treasury.
		   --
		   -- Selecting such a row would also starve the lane: the parent
		   -- consistency barrier refuses these writes at COMMIT, so the worker
		   -- would retry the same row forever and never reach a native hold it
		   -- could release. Excluding them here is what keeps the exit live.
		   AND execution.native_plan_id IS NOT NULL
		   AND execution.erc20_plan_id IS NULL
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
	`, blockchainIDs, TronProfile.CheckpointStream,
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
		// Deterministic within a transaction and spread across ticks: the
		// database clock's nanoseconds are as good a source as any here, and
		// unlike math/rand it needs no seeding decision.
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
