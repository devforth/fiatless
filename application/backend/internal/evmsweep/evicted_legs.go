package evmsweep

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"fiatless/internal/applog"
	"fiatless/internal/evmoutbound"
	"fiatless/internal/sqlfrag"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/google/uuid"
)

// Enough to cover a burst of stuck legs in one tick; the order is random, so none is starved.
const evictedLegBatch = 16

// A broadcast leg the chain does not hold yet, with the canonical block its nonce is read at.
type broadcastLegCheck struct {
	ExecutionID   uuid.UUID `gorm:"column:execution_id"`
	IntentID      uuid.UUID `gorm:"column:intent_id"`
	BlockchainID  uuid.UUID `gorm:"column:blockchain_id"`
	SourceAddress string    `gorm:"column:source_address"`
	Nonce         string    `gorm:"column:nonce"`
	TxHash        string    `gorm:"column:tx_hash"`
	WireBytes     []byte    `gorm:"column:wire_bytes"`
	AnchorHash    string    `gorm:"column:anchor_hash"`
	// Still in reconciliation with its case escalated, or settled and reorged out: sent again, never flagged.
	Escalated bool `gorm:"column:escalated"`
	// Settled and reorged out: its reorg case pages, so the node refusing its bytes does not fail the lane.
	Reorged bool `gorm:"column:reorged"`
}

// Legs broadcast over olderThan ago, or settled and reorged out, whose exact hash no canonical transaction carries.
func (s *ExecutionStore) broadcastLegsNotLanded(
	ctx context.Context,
	networkIDs []uuid.UUID,
	olderThan time.Duration,
) ([]broadcastLegCheck, error) {
	allowed, err := normalizeExecutionNetworks(networkIDs)
	if s == nil || s.db == nil || ctx == nil || err != nil || olderThan < 0 {
		return nil, ErrInvalidSweepReconciliation
	}
	var legs []broadcastLegCheck
	if err := s.db.WithContext(ctx).Raw(`
		SELECT execution.id AS execution_id,
		       intent.id AS intent_id,
		       execution.blockchain_id,
		       allocation.address AS source_address,
		       allocation.nonce::text AS nonce,
		       intent.tx_hash,
		       intent.signed_transaction_bytes AS wire_bytes,
		       checkpoint.last_block_hash AS anchor_hash,
		       execution.status = 'reorg_pending' AS escalated,
		       execution.status = 'reorg_pending' AS reorged
		  FROM evm_sweep_leg_executions AS execution
		  JOIN evm_sweep_signed_transaction_intents AS intent
		    ON intent.evm_sweep_leg_execution_id = execution.id
		   AND intent.blockchain_id = execution.blockchain_id
		  JOIN evm_sweep_nonce_allocations AS allocation
		    ON allocation.id = intent.evm_sweep_nonce_allocation_id
		   AND allocation.evm_sweep_leg_execution_id = execution.id
		   AND allocation.blockchain_id = execution.blockchain_id
		  JOIN chain_sync_checkpoints AS checkpoint
		    ON checkpoint.blockchain_id = execution.blockchain_id
		   AND checkpoint.stream = 'live:evm:canonical:v1'
		   AND `+sqlfrag.HealthyCheckpoint+`
		 WHERE execution.blockchain_id IN ?
		   -- reorg_pending holds exactly while its reorg case is unresolved.
		   AND ((execution.status = 'broadcast' AND allocation.status = 'broadcast') OR
		        (execution.status = 'reorg_pending' AND allocation.status = 'confirmed'))
		   AND intent.protocol = 'evm'
		   AND allocation.nonce IS NOT NULL
		   AND allocation.broadcast_at <= clock_timestamp() - (? * INTERVAL '1 microsecond')
		   AND NOT EXISTS (
		       SELECT 1
		         FROM chain_transactions AS landed
		        WHERE landed.blockchain_id = execution.blockchain_id
		          AND landed.tx_hash = intent.tx_hash
		          AND landed.state <> 'reverted'
		   )
		 ORDER BY random()
		 LIMIT ?
	`, allowed, olderThan.Microseconds(), evictedLegBatch).Scan(&legs).Error; err != nil {
		return nil, fmt.Errorf("find broadcast EVM sweep legs not on chain: %w", err)
	}
	return legs, nil
}

// Legs in reconciliation whose case escalated, on any code but invalid evidence, their bytes still not on chain.
func (s *ExecutionStore) escalatedLegsNotLanded(
	ctx context.Context,
	networkIDs []uuid.UUID,
) ([]broadcastLegCheck, error) {
	allowed, err := normalizeExecutionNetworks(networkIDs)
	if s == nil || s.db == nil || ctx == nil || err != nil {
		return nil, ErrInvalidSweepReconciliation
	}
	var legs []broadcastLegCheck
	if err := s.db.WithContext(ctx).Raw(`
		SELECT execution.id AS execution_id,
		       intent.id AS intent_id,
		       execution.blockchain_id,
		       allocation.address AS source_address,
		       allocation.nonce::text AS nonce,
		       intent.tx_hash,
		       intent.signed_transaction_bytes AS wire_bytes,
		       checkpoint.last_block_hash AS anchor_hash,
		       TRUE AS escalated
		  FROM evm_sweep_reconciliation_cases AS reconciliation
		  JOIN evm_sweep_leg_executions AS execution
		    ON execution.id = reconciliation.evm_sweep_leg_execution_id
		   AND execution.blockchain_id = reconciliation.blockchain_id
		  JOIN evm_sweep_signed_transaction_intents AS intent
		    ON intent.id = reconciliation.signed_transaction_intent_id
		   AND intent.evm_sweep_leg_execution_id = execution.id
		   AND intent.blockchain_id = execution.blockchain_id
		  JOIN evm_sweep_nonce_allocations AS allocation
		    ON allocation.id = intent.evm_sweep_nonce_allocation_id
		   AND allocation.evm_sweep_leg_execution_id = execution.id
		   AND allocation.blockchain_id = execution.blockchain_id
		  JOIN chain_sync_checkpoints AS checkpoint
		    ON checkpoint.blockchain_id = execution.blockchain_id
		   AND checkpoint.stream = 'live:evm:canonical:v1'
		   AND `+sqlfrag.HealthyCheckpoint+`
		 WHERE reconciliation.blockchain_id IN ?
		   AND reconciliation.status = 'operator_attention'
		   AND reconciliation.attention_reason_code <> ?
		   AND execution.status = 'reconciliation_required'
		   AND allocation.status = 'reconciliation_required'
		   AND intent.protocol = 'evm'
		   AND allocation.nonce IS NOT NULL
		   AND NOT EXISTS (
		       SELECT 1
		         FROM chain_transactions AS landed
		        WHERE landed.blockchain_id = execution.blockchain_id
		          AND landed.tx_hash = intent.tx_hash
		          AND landed.state <> 'reverted'
		   )
		 ORDER BY random()
		 LIMIT ?
	`, allowed, sweepReconciliationEvidenceInvalidCode, evictedLegBatch).
		Scan(&legs).Error; err != nil {
		return nil, fmt.Errorf("find escalated EVM sweep legs not on chain: %w", err)
	}
	return legs, nil
}

// The persisted bytes decode to the leg's own hash, sender and nonce, or they are not sent.
func (leg broadcastLegCheck) transaction() (*types.Transaction, common.Address, error) {
	var signed types.Transaction
	if err := signed.UnmarshalBinary(leg.WireBytes); err != nil ||
		strings.ToLower(signed.Hash().Hex()) != leg.TxHash || signed.ChainId() == nil {
		return nil, common.Address{}, ErrSweepReconciliationConflict
	}
	sender, err := types.Sender(types.LatestSignerForChainID(signed.ChainId()), &signed)
	nonce, nonceErr := strconv.ParseUint(leg.Nonce, 10, 64)
	if err != nil || nonceErr != nil || strings.ToLower(sender.Hex()) != leg.SourceAddress ||
		signed.Nonce() != nonce {
		return nil, common.Address{}, ErrSweepReconciliationConflict
	}
	return &signed, sender, nil
}

// A leg the node no longer knows, whose nonce is unconsumed at the scanner's block, is sent again byte for byte.
// One no block takes at its fee, or whose nonce another transaction took, is flagged for an operator instead.
func (w *SweepWorker) rebroadcastEvictedLegs(ctx context.Context) error {
	legs, err := w.store.broadcastLegsNotLanded(ctx, w.networkIDs, w.retryDelay)
	if err != nil {
		return err
	}
	escalated, err := w.store.escalatedLegsNotLanded(ctx, w.networkIDs)
	if err != nil {
		return err
	}
	for _, leg := range append(legs, escalated...) {
		network, ok := w.networks[leg.BlockchainID]
		if !ok {
			continue
		}
		// A node that cannot answer one leg cannot answer the next; the next tick tries again.
		if err := w.recoverBroadcastLeg(ctx, network, leg); err != nil {
			return err
		}
	}
	return nil
}

func (w *SweepWorker) recoverBroadcastLeg(
	ctx context.Context,
	network SweepWorkerNetwork,
	leg broadcastLegCheck,
) error {
	signed, sender, err := leg.transaction()
	if err != nil {
		return err
	}
	readContext, cancelRead := context.WithTimeout(ctx, w.observationTimeout)
	defer cancelRead()
	if err := verifySweepWorkerChainID(readContext, network); err != nil {
		return err
	}
	_, pending, lookupErr := network.node.TransactionByHash(readContext, signed.Hash())
	// Mined: the scanner records it and settlement takes it from there.
	if lookupErr == nil && !pending {
		return nil
	}
	held := lookupErr == nil
	if !held && !errors.Is(lookupErr, ethereum.NotFound) {
		return &SweepWorkerNodeError{cause: lookupErr}
	}
	if !held {
		nonce, err := evmoutbound.NonceAtCanonicalBlock(readContext, network.node, sender, common.HexToHash(leg.AnchorHash))
		if err != nil {
			return &SweepWorkerNodeError{cause: err}
		}
		// The scanner has this block and not our hash: the nonce went to another transaction.
		if nonce > signed.Nonce() {
			if leg.Escalated {
				return nil
			}
			return w.store.flagLeg(ctx, leg, w.owner, consumedLegCode)
		}
	}
	head, err := network.node.HeaderByNumber(readContext, nil)
	if err != nil || head == nil {
		return &SweepWorkerNodeError{cause: err}
	}
	cancelRead()
	if head.BaseFee != nil && signed.GasFeeCap().Cmp(head.BaseFee) < 0 {
		if leg.Escalated {
			return nil
		}
		return w.store.flagLeg(ctx, leg, w.owner, underpricedLegCode)
	}
	if held {
		return nil
	}

	sendContext, cancelSend := context.WithTimeout(ctx, w.broadcastTimeout)
	defer cancelSend()
	providerHash, err := network.node.SendRawTransaction(sendContext, bytes.Clone(leg.WireBytes))
	// A JSON-RPC error is the node's answer, e.g. a source whose funding the reorg replaced.
	var refusal gethrpc.Error
	if leg.Reorged && errors.As(err, &refusal) {
		applog.L().Warn("the node refused a reorged EVM sweep leg's bytes; its reorg case stays open",
			"execution_id", leg.ExecutionID, "tx_hash", leg.TxHash, "error", err)
		return nil
	}
	if err != nil {
		return &SweepWorkerNodeError{cause: err}
	}
	if strings.ToLower(providerHash.Hex()) != leg.TxHash {
		return ErrSweepWorkerHashDrift
	}
	return nil
}

// Why a broadcast leg is flagged, and the case generation each reason takes. An operator is told;
// nothing is released or replaced.
const (
	underpricedLegCode = "max_fee_below_base_fee"
	consumedLegCode    = "nonce_consumed_elsewhere"
)

var legFlagGeneration = map[string]int{underpricedLegCode: 2, consumedLegCode: 3}

// One case per signed leg and reason, opened straight into attention beside the broadcast leg. It moves nothing.
func (s *ExecutionStore) flagLeg(ctx context.Context, leg broadcastLegCheck, owner, reason string) error {
	if err := s.db.WithContext(ctx).Exec(`
		WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
		INSERT INTO evm_sweep_reconciliation_cases (
			id, blockchain_id, evm_sweep_leg_execution_id, signed_transaction_intent_id,
			generation, reason_code, status, next_attempt_at,
			last_safe_error_code, last_error_at, attention_reason_code, attention_requested_at,
			created_by, created_at, updated_at)
		SELECT ?, ?, ?, ?, ?, ?, 'operator_attention', NULL,
		       ?, now, ?, now, ?, now, now
		  FROM db_time
		ON CONFLICT DO NOTHING
	`, uuid.New(), leg.BlockchainID, leg.ExecutionID, leg.IntentID, legFlagGeneration[reason], reason,
		reason, reason, owner).Error; err != nil {
		return fmt.Errorf("flag the EVM sweep leg: %w", err)
	}
	return nil
}

// A flagged leg whose exact bytes landed closes its case through the exact-landing exit.
func (s *ExecutionStore) closeLandedLegFlags(ctx context.Context, owner string, networkIDs []uuid.UUID) error {
	allowed, err := normalizeExecutionNetworks(networkIDs)
	if err != nil {
		return err
	}
	if err := s.db.WithContext(ctx).Exec(`
		WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
		UPDATE evm_sweep_reconciliation_cases AS reconciliation
		   SET status = 'resolved', resolution_code = ?, resolution_actor_id = ?,
		       resolved_at = db_time.now, updated_at = db_time.now
		  FROM db_time
		 WHERE reconciliation.blockchain_id IN ?
		   AND reconciliation.status = 'operator_attention'
		   AND reconciliation.reason_code IN ?
		   AND EXISTS (
		       SELECT 1
		         FROM evm_sweep_signed_transaction_intents AS intent
		         JOIN chain_transactions AS landed
		           ON landed.blockchain_id = intent.blockchain_id
		          AND landed.tx_hash = intent.tx_hash
		        WHERE intent.id = reconciliation.signed_transaction_intent_id
		          AND landed.state <> 'reverted'
		   )
	`, sweepReconciliationObservedResolution, owner, allowed,
		[]string{underpricedLegCode, consumedLegCode}).Error; err != nil {
		return fmt.Errorf("close the flags of landed EVM sweep legs: %w", err)
	}
	return nil
}
