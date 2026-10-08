package evmsweep

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"fiatless/internal/dbclock"
	"fiatless/internal/evmoutbound"
	"fiatless/internal/models"
	"fiatless/internal/outbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Enough to cover a burst of stuck legs in one tick; the order is random, so none is starved.
const consumedLegBatch = 16

// A signed EVM leg not on chain, its fee hold still active, and the confirmed block to read its source at.
type consumedLegCheck struct {
	evmoutbound.ConsumedNonceCheck
	ExecutionID      uuid.UUID `gorm:"column:execution_id"`
	ItemID           uuid.UUID `gorm:"column:item_id"`
	FeeReservationID uuid.UUID `gorm:"column:fee_reservation_id"`
	// A reorged gas top-up: its open case, its never-signed token leg, and whether the plan ends with it.
	ReorgedTopUp bool       `gorm:"column:reorged_top_up"`
	CaseID       *uuid.UUID `gorm:"column:case_id"`
	TokenLegID   *uuid.UUID `gorm:"column:token_leg_id"`
	EndsPlan     bool       `gorm:"column:ends_plan"`
}

// Mirrors what the schema admits for the release, so the worker never spins on a refused one.
func (s *ExecutionStore) consumedLegCandidates(
	ctx context.Context,
	networkIDs []uuid.UUID,
) ([]consumedLegCheck, error) {
	allowed, err := normalizeExecutionNetworks(networkIDs)
	if s == nil || s.db == nil || ctx == nil || err != nil {
		return nil, ErrInvalidSweepReconciliation
	}
	var legs []consumedLegCheck
	if err := s.db.WithContext(ctx).Raw(`
		SELECT execution.id AS execution_id,
		       execution.evm_sweep_item_id AS item_id,
		       execution.fee_reservation_id,
		       execution.blockchain_id,
		       allocation.address AS source_address,
		       allocation.nonce::text AS nonce,
		       confirmed_block.id AS block_id,
		       confirmed_block.position AS block_position,
		       confirmed_block.block_hash
		  FROM evm_sweep_leg_executions AS execution
		  JOIN evm_sweep_nonce_allocations AS allocation
		    ON allocation.evm_sweep_leg_execution_id = execution.id
		   AND allocation.blockchain_id = execution.blockchain_id
		   AND allocation.status IN ('broadcast','reconciliation_required')
		   AND allocation.nonce IS NOT NULL
		  JOIN evm_sweep_signed_transaction_intents AS intent
		    ON intent.evm_sweep_nonce_allocation_id = allocation.id
		   AND intent.evm_sweep_leg_execution_id = execution.id
		  JOIN evm_sweep_items AS item
		    ON item.id = execution.evm_sweep_item_id
		   AND item.status = 'reserved'
		  JOIN evm_sweep_fee_reservations AS reservation
		    ON reservation.id = execution.fee_reservation_id
		   AND reservation.status = 'active'
		  JOIN chain_blocks AS confirmed_block
		    ON confirmed_block.blockchain_id = execution.blockchain_id
		   AND confirmed_block.status = 'canonical'
		   AND confirmed_block.position = evm_confirmed_position(execution.blockchain_id)
		 WHERE execution.blockchain_id IN ?
		   -- A broadcast leg once the eviction check has seen its nonce taken at the scanner's block.
		   AND (execution.status = 'reconciliation_required' OR (
		        execution.status = 'broadcast' AND EXISTS (
		            SELECT 1
		              FROM evm_sweep_reconciliation_cases AS flag
		             WHERE flag.evm_sweep_leg_execution_id = execution.id
		               AND flag.reason_code = ?)))
		   AND intent.protocol = 'evm'
		   -- The whole plan ends with this leg; a reorged top-up parked on the proof of its taken nonce has ended.
		   AND NOT EXISTS (
		       SELECT 1
		         FROM evm_sweep_leg_executions AS sibling
		        WHERE sibling.fee_reservation_id = execution.fee_reservation_id
		          AND sibling.id <> execution.id
		          AND sibling.status <> 'settled'
		          AND NOT (
		              sibling.kind = 'gas_top_up' AND sibling.status = 'operator_attention'
		              AND sibling.attention_reason_code IN (?, ?)
		              AND EXISTS (
		                  SELECT 1
		                    FROM evm_sweep_nonce_allocations AS sibling_allocation
		                    JOIN evm_sweep_signed_transaction_intents AS sibling_intent
		                      ON sibling_intent.evm_sweep_nonce_allocation_id = sibling_allocation.id
		                   WHERE sibling_allocation.evm_sweep_leg_execution_id = sibling.id
		                     AND sibling_allocation.status = 'confirmed'
		                     AND evm_nonce_consumed_elsewhere(sibling_allocation.blockchain_id,
		                         sibling_allocation.address, sibling_allocation.nonce, sibling_intent.tx_hash)))
		   )
		   AND NOT EXISTS (
		       SELECT 1
		         FROM evm_sweep_broadcast_attempts AS attempt
		        WHERE attempt.signed_transaction_intent_id = intent.id
		          AND attempt.status = 'started'
		   )
		   AND NOT EXISTS (
		       SELECT 1
		         FROM chain_transactions AS landed
		        WHERE landed.blockchain_id = execution.blockchain_id
		          AND landed.tx_hash = intent.tx_hash
		          AND landed.state <> 'reverted'
		   )
		 ORDER BY random()
		 LIMIT ?
	`, allowed, consumedLegCode, consumedLegCode, reorgDoorCode, consumedLegBatch).Scan(&legs).Error; err != nil {
		return nil, fmt.Errorf("find signed EVM sweep legs a consumed nonce may end: %w", err)
	}
	var reorged []consumedLegCheck
	if err := s.db.WithContext(ctx).Raw(`
		SELECT execution.id AS execution_id,
		       execution.evm_sweep_item_id AS item_id,
		       execution.fee_reservation_id,
		       execution.blockchain_id,
		       allocation.address AS source_address,
		       allocation.nonce::text AS nonce,
		       confirmed_block.id AS block_id,
		       confirmed_block.position AS block_position,
		       confirmed_block.block_hash,
		       TRUE AS reorged_top_up,
		       reorg_case.id AS case_id,
		       unsigned_token.id AS token_leg_id,
		       (token.id IS NULL OR unsigned_token.id IS NOT NULL) AS ends_plan
		  FROM evm_sweep_leg_executions AS execution
		  JOIN evm_sweep_nonce_allocations AS allocation
		    ON allocation.evm_sweep_leg_execution_id = execution.id
		   AND allocation.blockchain_id = execution.blockchain_id
		   AND allocation.status = 'confirmed'
		   AND allocation.nonce IS NOT NULL
		  JOIN evm_sweep_signed_transaction_intents AS intent
		    ON intent.evm_sweep_nonce_allocation_id = allocation.id
		   AND intent.evm_sweep_leg_execution_id = execution.id
		  JOIN evm_sweep_items AS item
		    ON item.id = execution.evm_sweep_item_id
		   AND item.status = 'reserved'
		  JOIN evm_sweep_fee_reservations AS reservation
		    ON reservation.id = execution.fee_reservation_id
		   AND reservation.status = 'active'
		  JOIN chain_blocks AS confirmed_block
		    ON confirmed_block.blockchain_id = execution.blockchain_id
		   AND confirmed_block.status = 'canonical'
		   AND confirmed_block.position = evm_confirmed_position(execution.blockchain_id)
		  LEFT JOIN evm_sweep_canonical_reorg_cases AS reorg_case
		    ON reorg_case.evm_sweep_leg_execution_id = execution.id
		   AND reorg_case.status = 'open'
		  LEFT JOIN evm_sweep_leg_executions AS token
		    ON token.fee_reservation_id = execution.fee_reservation_id
		   AND token.id <> execution.id
		  -- The token leg ends with the plan only if it never signed: signed bytes would still land.
		  LEFT JOIN LATERAL (
		       SELECT token.id
		        WHERE token.status = 'signing' AND token.lease_expires_at <= clock_timestamp()
		          AND NOT EXISTS (SELECT 1 FROM evm_sweep_nonce_allocations AS token_allocation
		                           WHERE token_allocation.evm_sweep_leg_execution_id = token.id)
		          AND NOT EXISTS (SELECT 1 FROM evm_sweep_signed_transaction_intents AS token_intent
		                           WHERE token_intent.evm_sweep_leg_execution_id = token.id)
		          AND NOT EXISTS (SELECT 1 FROM evm_sweep_broadcast_attempts AS token_attempt
		                           WHERE token_attempt.evm_sweep_leg_execution_id = token.id)
		          AND NOT EXISTS (SELECT 1 FROM evm_sweep_reconciliation_cases AS token_reconciliation
		                           WHERE token_reconciliation.evm_sweep_leg_execution_id = token.id)
		  ) AS unsigned_token ON TRUE
		 WHERE execution.blockchain_id IN ?
		   AND execution.kind = 'gas_top_up'
		   AND intent.protocol = 'evm'
		   -- Waiting on its case, or parked with its plan to end or, beside a signed token leg, no proof yet.
		   AND ((execution.status = 'reorg_pending' AND reorg_case.id IS NOT NULL) OR
		        (execution.status = 'operator_attention' AND execution.attention_reason_code IN (?, ?)
		         AND (token.id IS NULL OR unsigned_token.id IS NOT NULL OR
		              NOT evm_nonce_consumed_elsewhere(allocation.blockchain_id, allocation.address, allocation.nonce,
		                  intent.tx_hash))))
		   AND NOT EXISTS (
		       SELECT 1
		         FROM evm_sweep_broadcast_attempts AS attempt
		        WHERE attempt.signed_transaction_intent_id = intent.id
		          AND attempt.status = 'started'
		   )
		   AND NOT EXISTS (
		       SELECT 1
		         FROM chain_transactions AS landed
		        WHERE landed.blockchain_id = execution.blockchain_id
		          AND landed.tx_hash = intent.tx_hash
		          AND landed.state <> 'reverted'
		   )
		 ORDER BY random()
		 LIMIT ?
	`, allowed, consumedLegCode, reorgDoorCode, consumedLegBatch).Scan(&reorged).Error; err != nil {
		return nil, fmt.Errorf("find reorged EVM sweep top-ups a consumed nonce may end: %w", err)
	}
	return append(legs, reorged...), nil
}

// The door's code on a leg it closed (ops.ReorgCaseClosedCode, which imports this package).
const reorgDoorCode = "closed_by_operator"

// One transaction: the proof, then the leg parks, its allocation is replaced, its cases resolve, its item skips
// and its fee hold goes back to the project. Write order matters: each guard reads the row before it.
func (s *ExecutionStore) releaseConsumedLeg(
	ctx context.Context,
	leg consumedLegCheck,
	accountNonce uint64,
	provider string,
	owner string,
) error {
	if leg.ReorgedTopUp {
		return s.endReorgedTopUpPlan(ctx, leg, accountNonce, provider, owner)
	}
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// The session first, as every sweep transition takes it: no reconciliation claims the leg meanwhile.
		if _, err := lockReservationSessionForItem(tx, leg.ItemID); err != nil {
			return err
		}
		var running int64
		if err := tx.Raw(`
			SELECT count(*) FROM evm_sweep_reconciliation_cases
			 WHERE evm_sweep_leg_execution_id = ? AND status = 'running'`, leg.ExecutionID).Scan(&running).Error; err != nil {
			return fmt.Errorf("read the leg's running reconciliation: %w", err)
		}
		// A worker holds its lease; parking now would strand its case. The next tick releases.
		if running > 0 {
			return nil
		}
		if err := evmoutbound.RecordNonceConsumption(tx, leg.ConsumedNonceCheck, accountNonce, provider, owner); err != nil {
			return err
		}
		now, err := dbclock.Wall(tx)
		if err != nil {
			return err
		}
		result := tx.Exec(`
			UPDATE evm_sweep_leg_executions
			   SET status = 'operator_attention', attention_reason_code = ?, attention_requested_at = ?,
			       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL, updated_at = ?
			 WHERE id = ? AND blockchain_id = ? AND status IN ('broadcast','reconciliation_required')
		`, consumedLegCode, now, now, leg.ExecutionID, leg.BlockchainID)
		if err := requireOneRow(result, "park the leg whose nonce was taken", ErrExecutionConflict); err != nil {
			return err
		}
		result = tx.Exec(`
			UPDATE evm_sweep_nonce_allocations
			   SET status = 'replaced', terminal_at = ?, updated_at = ?
			 WHERE evm_sweep_leg_execution_id = ? AND blockchain_id = ? AND nonce IS NOT NULL
			   AND status IN ('broadcast','reconciliation_required')
		`, now, now, leg.ExecutionID, leg.BlockchainID)
		if err := requireOneRow(result, "replace the taken nonce's allocation", ErrExecutionConflict); err != nil {
			return err
		}
		if err := tx.Exec(`
			UPDATE evm_sweep_reconciliation_cases
			   SET status = 'resolved', resolution_code = ?, resolution_actor_id = ?, resolved_at = ?,
			       next_attempt_at = NULL, updated_at = ?
			 WHERE evm_sweep_leg_execution_id = ? AND blockchain_id = ?
			   AND status IN ('pending','retry','operator_attention')
		`, consumedLegCode, owner, now, now, leg.ExecutionID, leg.BlockchainID).Error; err != nil {
			return fmt.Errorf("resolve the cases of the leg whose nonce was taken: %w", err)
		}
		return endConsumedPlan(tx, leg, owner, now)
	})
	if err != nil {
		return normalizeExecutionError(err)
	}
	return nil
}

// The item skips and its fee hold goes back to the project.
func endConsumedPlan(tx *gorm.DB, leg consumedLegCheck, owner string, now time.Time) error {
	result := tx.Exec(`
		UPDATE evm_sweep_items
		   SET status = 'skipped', skip_reason_code = ?, updated_at = ?
		 WHERE id = ? AND blockchain_id = ? AND status = 'reserved'
	`, consumedLegCode, now, leg.ItemID, leg.BlockchainID)
	if err := requireOneRow(result, "skip the item whose nonce was taken", ErrExecutionConflict); err != nil {
		return err
	}
	result = tx.Exec(`
		UPDATE evm_sweep_fee_reservations
		   SET status = 'released', release_reason_code = ?, released_by = ?,
		       terminal_at = ?, updated_at = ?
		 WHERE id = ? AND evm_sweep_item_id = ? AND status = 'active'
	`, consumedLegCode, owner, now, now, leg.FeeReservationID, leg.ItemID)
	return requireOneRow(result, "release the fee hold of the leg whose nonce was taken", ErrExecutionConflict)
}

// A reorged top-up whose nonce was taken never lands: it parks on the proof; the plan ends unless the token leg signed.
func (s *ExecutionStore) endReorgedTopUpPlan(
	ctx context.Context, leg consumedLegCheck, accountNonce uint64, provider, owner string,
) error {
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if _, err := lockReservationSessionForItem(tx, leg.ItemID); err != nil {
			return err
		}
		if err := evmoutbound.RecordNonceConsumption(tx, leg.ConsumedNonceCheck, accountNonce, provider, owner); err != nil {
			return err
		}
		now, err := dbclock.Wall(tx)
		if err != nil {
			return err
		}
		if leg.CaseID != nil {
			if err := supersedeReorgedTopUpCase(tx, leg, accountNonce, owner, now); err != nil {
				return err
			}
		}
		if !leg.EndsPlan {
			return nil
		}
		if leg.TokenLegID != nil {
			result := tx.Exec(`
				UPDATE evm_sweep_leg_executions
				   SET status = 'operator_attention', attention_reason_code = ?, attention_requested_at = ?,
				       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL, updated_at = ?
				 WHERE id = ? AND blockchain_id = ? AND status = 'signing'
				   AND lease_expires_at <= clock_timestamp()
			`, consumedLegCode, now, now, *leg.TokenLegID, leg.BlockchainID)
			if err := requireOneRow(result, "park the never-signed token leg", ErrExecutionConflict); err != nil {
				return err
			}
		}
		return endConsumedPlan(tx, leg, owner, now)
	})
	if err != nil {
		return normalizeExecutionError(err)
	}
	return nil
}

// The case first, as the door and the confirmation worker lock it, then the leg it waits on.
func supersedeReorgedTopUpCase(
	tx *gorm.DB, leg consumedLegCheck, accountNonce uint64, owner string, now time.Time,
) error {
	var reorgCase struct {
		Generation int64  `gorm:"column:generation"`
		TxHash     string `gorm:"column:tx_hash"`
	}
	found := tx.Raw(`
		SELECT generation, tx_hash FROM evm_sweep_canonical_reorg_cases
		 WHERE id = ? AND evm_sweep_leg_execution_id = ? AND status = 'open'
		 FOR UPDATE`, *leg.CaseID, leg.ExecutionID).Scan(&reorgCase)
	if err := requireOneRow(found, "lock the reorged top-up's case", ErrExecutionConflict); err != nil {
		return err
	}
	result := tx.Exec(`
		UPDATE evm_sweep_leg_executions
		   SET status = 'operator_attention', attention_reason_code = ?, attention_requested_at = ?, updated_at = ?
		 WHERE id = ? AND blockchain_id = ? AND status = 'reorg_pending'
	`, consumedLegCode, now, now, leg.ExecutionID, leg.BlockchainID)
	if err := requireOneRow(result, "park the reorged top-up", ErrExecutionConflict); err != nil {
		return err
	}
	metadata, err := json.Marshal(map[string]any{
		"case_id": leg.CaseID.String(), "generation": reorgCase.Generation, "code": consumedLegCode,
		"tx_hash": reorgCase.TxHash, "nonce": leg.Nonce, "account_nonce": accountNonce,
		"proof_block_position": leg.BlockPosition, "proof_block_hash": leg.BlockHash,
	})
	if err != nil {
		return fmt.Errorf("encode the reorged top-up's audit: %w", err)
	}
	auditID := uuid.New()
	if err := tx.Exec(`
		INSERT INTO audit_events (
			id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at, created_at
		) VALUES (?, ?, ?, 'sweep.canonical_reorg_superseded', 'evm_sweep_leg_execution', ?, ?::jsonb, ?, ?)`,
		auditID, models.AuditActorTypeWorker, owner, leg.ExecutionID.String(), string(metadata), now, now,
	).Error; err != nil {
		return fmt.Errorf("append the reorged top-up's audit: %w", err)
	}
	result = tx.Exec(`
		UPDATE evm_sweep_canonical_reorg_cases
		   SET status = 'resolved', resolved_at = ?, updated_at = ?,
		       superseded_reason_code = ?, superseded_audit_event_id = ?
		 WHERE id = ? AND status = 'open'
	`, now, now, consumedLegCode, auditID, *leg.CaseID)
	if err := requireOneRow(result, "resolve the reorged top-up's case", ErrExecutionConflict); err != nil {
		return err
	}
	return outbound.ThawSweepReorgCaseAccounts(tx, *leg.CaseID, now)
}

// A leg whose nonce another transaction took at a confirmed block ends: the account nonce read there is the proof.
func (w *SweepWorker) releaseConsumedLegs(ctx context.Context) error {
	legs, err := w.store.consumedLegCandidates(ctx, w.networkIDs)
	if err != nil {
		return err
	}
	for _, leg := range legs {
		network, ok := w.networks[leg.BlockchainID]
		if !ok {
			continue
		}
		readContext, cancelRead := context.WithTimeout(ctx, w.observationTimeout)
		if err := verifySweepWorkerChainID(readContext, network); err != nil {
			cancelRead()
			return err
		}
		accountNonce, consumed, err := leg.Consumed(readContext, network.node)
		cancelRead()
		if err != nil {
			// A node that cannot answer one leg cannot answer the next; the next tick tries again.
			return &SweepWorkerNodeError{cause: err}
		}
		if !consumed {
			continue
		}
		if err := w.store.releaseConsumedLeg(ctx, leg, accountNonce, network.providerID, w.owner); err != nil {
			return err
		}
	}
	return nil
}
