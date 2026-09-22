package evmsweep

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const tronExpiredUnsentCandidateWindow = 20

// Reason codes are pinned by the schema.
const (
	tronExpiredUnsentSkipReason         = "expired_unsent"
	tronExpiredUnsentReleaseReason      = "expired_without_inclusion"
	tronRejectedBeforeSendReleaseReason = "rejected_before_send"
	tronExpiredUnsentParkReason         = "expiry_proof_refused"
)

var ErrNoExpiredUnsentExecution = errors.New("no expired-unsent sweep execution")

// The trigger enforces the proofs; the execution goes first because the item's skip is gated on it.
// Releasing a shared hold after a settled top-up loses nothing: that spend is its own settlement row.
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

		// Lease columns must be NULL off 'signing'; the fence and attempt counters must not move.
		result := tx.Exec(`
			UPDATE evm_sweep_leg_executions
			   SET status = 'expired_unsent',
			       lease_owner = NULL,
			       lease_acquired_at = NULL,
			       lease_expires_at = NULL,
			       updated_at = clock_timestamp()
			 WHERE id = ? AND blockchain_id = ? AND status = ?
		`, candidate.ExecutionID, candidate.BlockchainID, candidate.Status)
		if err := requireOneRow(
			result, "terminalise expired-unsent execution", ErrExecutionConflict,
		); err != nil {
			return err
		}

		// broadcast_at stays: whether the bytes reached a node is real information either way.
		result = tx.Exec(`
			UPDATE evm_sweep_nonce_allocations
			   SET status = 'expired_unsent',
			       terminal_at = clock_timestamp(),
			       updated_at = clock_timestamp()
			 WHERE evm_sweep_leg_execution_id = ? AND blockchain_id = ?
			   AND nonce IS NULL AND terminal_at IS NULL
		`, candidate.ExecutionID, candidate.BlockchainID)
		if err := requireOneRow(
			result, "terminalise expired-unsent allocation", ErrExecutionConflict,
		); err != nil {
			return err
		}

		result = tx.Exec(`
			UPDATE evm_sweep_items
			   SET status = 'skipped', skip_reason_code = ?,
			       updated_at = clock_timestamp()
			 WHERE id = ? AND blockchain_id = ? AND status = 'reserved'
		`, tronExpiredUnsentSkipReason, candidate.ItemID, candidate.BlockchainID)
		if err := requireOneRow(
			result, "skip the expired-unsent item", ErrExecutionConflict,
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
		`, candidate.Proof, owner,
			candidate.FeeReservationID, candidate.ItemID)
		return requireOneRow(
			result, "release the expired-unsent fee hold", ErrExecutionConflict,
		)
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

// Parks a trigger-refused row so it cannot block every other hold; no money moves.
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
	Proof            string    `gorm:"column:proof"`
}

// Mirrors the trigger so the worker never spins on a refused exit; the trigger stays the authority.
func claimExpiredUnsentCandidate(
	tx *gorm.DB,
	blockchainIDs []uuid.UUID,
) (expiredUnsentCandidate, error) {
	// A window, not LIMIT 1: a strict order starves the lane on one row the trigger refuses.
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

// Every attempt was durably rejected before its send; one ambiguous or accepted attempt disqualifies it.
const rejectedBeforeSendProof = `(
		       EXISTS (
		           SELECT 1
		             FROM evm_sweep_broadcast_attempts AS attempt
		            WHERE attempt.signed_transaction_intent_id = intent.id
		       )
		       AND NOT EXISTS (
		           SELECT 1
		             FROM evm_sweep_broadcast_attempts AS attempt
		            WHERE attempt.signed_transaction_intent_id = intent.id
		              AND NOT (
		                  attempt.status = 'rejected'
		                  AND (attempt.safe_context->>'network_send_attempted') = 'false'
		              )
		       )
		   )`

func expiredUnsentCandidateSQL() string {
	return `
		SELECT execution.id AS execution_id,
		       execution.evm_sweep_item_id AS item_id,
		       execution.blockchain_id,
		       execution.fee_reservation_id,
		       execution.status,
		       CASE WHEN ` + rejectedBeforeSendProof + `
		            THEN '` + tronRejectedBeforeSendReleaseReason + `'
		            ELSE '` + tronExpiredUnsentReleaseReason + `' END AS proof
		  FROM evm_sweep_leg_executions AS execution
		  JOIN evm_sweep_nonce_allocations AS allocation
		    ON allocation.evm_sweep_leg_execution_id = execution.id
		   AND allocation.blockchain_id = execution.blockchain_id
		   AND allocation.nonce IS NULL
		  JOIN evm_sweep_signed_transaction_intents AS intent
		    ON intent.evm_sweep_nonce_allocation_id = allocation.id
		  -- Each family's horizon sidecar: Tron's wall-clock expiration, XRPL's
		  -- last ledger, Solana's last valid block height. At most one matches.
		  LEFT JOIN tron_sweep_transaction_intents AS sidecar
		    ON sidecar.signed_transaction_intent_id = intent.id
		  LEFT JOIN xrpl_sweep_transaction_intents AS xrpl_sidecar
		    ON xrpl_sidecar.signed_transaction_intent_id = intent.id
		  LEFT JOIN solana_sweep_transaction_intents AS solana_sidecar
		    ON solana_sidecar.signed_transaction_intent_id = intent.id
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
		          AND chain_transaction.tx_hash = intent.tx_hash
		          AND chain_transaction.state <> 'reverted'
		   )
		   AND (
		       -- Proof one, any family: rejected before send. The bytes never
		       -- reached a node, so the chain's silence needs no scanner to
		       -- vouch for it and no expiration to pass. On Nile (2026-09-14) a
		       -- token leg rejected before send held the project's TRX for
		       -- eleven hours behind the expiry proof below; on Solana and
		       -- XRPL such a leg had no exit at all.
		       ` + rejectedBeforeSendProof + `
		       OR (
		           -- Proof two, Tron only: the expiration has passed, the
		           -- definitive no-send proof for bytes that may have been sent.
		           sidecar.expiration IS NOT NULL
		           AND sidecar.expiration <= clock_timestamp()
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
		       )
		       OR (
		           -- Proof three, XRPL: the ledger the scanner has committed is past
		           -- LastLedgerSequence, so the bytes can never be applied. The same
		           -- test xrpl_signed_send_is_provably_absent makes for withdrawals.
		           xrpl_sidecar.last_ledger_sequence IS NOT NULL
		           AND EXISTS (
		               SELECT 1
		                 FROM chain_sync_checkpoints AS checkpoint
		                WHERE checkpoint.blockchain_id = execution.blockchain_id
		                  AND checkpoint.stream = '` + XRPLProfile.CheckpointStream + `'
		                  AND checkpoint.scanner_stale IS FALSE
		                  AND checkpoint.scanner_lag = 0
		                  AND checkpoint.halted_at IS NULL
		                  AND checkpoint.halt_reason IS NULL
		                  AND checkpoint.last_error IS NULL
		                  AND checkpoint.next_position > xrpl_sidecar.last_ledger_sequence
		           )
		       )
		       OR (
		           -- Proof four, Solana: the newest canonical block the scanner
		           -- committed is past lastValidBlockHeight. A HEIGHT, read from the
		           -- block row's metadata (the Solana source records it): slots skip
		           -- and heights do not, so no checkpoint position can stand in.
		           solana_sidecar.last_valid_block_height IS NOT NULL
		           AND EXISTS (
		               SELECT 1
		                 FROM chain_sync_checkpoints AS checkpoint
		                WHERE checkpoint.blockchain_id = execution.blockchain_id
		                  AND checkpoint.stream = '` + SolanaProfile.CheckpointStream + `'
		                  AND checkpoint.scanner_stale IS FALSE
		                  AND checkpoint.scanner_lag = 0
		                  AND checkpoint.halted_at IS NULL
		                  AND checkpoint.halt_reason IS NULL
		                  AND checkpoint.last_error IS NULL
		           )
		           AND (
		               SELECT (block.metadata->>'block_height')::bigint
		                 FROM chain_blocks AS block
		                WHERE block.blockchain_id = execution.blockchain_id
		                  AND block.status = 'canonical'
		                  AND (block.metadata->>'block_height') IS NOT NULL
		                ORDER BY block.position DESC
		                LIMIT 1
		           ) > solana_sidecar.last_valid_block_height
		       )
		   )
		 ORDER BY COALESCE(sidecar.expiration, execution.updated_at), execution.id
		 FOR UPDATE OF execution SKIP LOCKED
		 LIMIT ?
	`
}
