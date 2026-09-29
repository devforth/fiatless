package evmoutbound

import (
	"context"
	"fmt"

	"github.com/google/uuid"
)

// A signed payout not on chain whose nonce may have gone elsewhere: in reconciliation, broadcast and already
// flagged as consumed at the scanner's block, or reorged out after it was linked. Nothing proves it taken yet.
func (s *Store) consumedPayoutCandidates(ctx context.Context, networkIDs []uuid.UUID) ([]ConsumedNonceCheck, error) {
	allowed, err := normalizeReconciliationNetworkAllowlist(networkIDs)
	if err != nil {
		return nil, err
	}
	var payouts []ConsumedNonceCheck
	if err := s.db.WithContext(ctx).Raw(`
		SELECT withdrawal.blockchain_id,
		       allocation.address AS source_address,
		       allocation.nonce::text AS nonce,
		       confirmed_block.id AS block_id,
		       confirmed_block.position AS block_position,
		       confirmed_block.block_hash
		  FROM withdrawals AS withdrawal
		  JOIN evm_nonce_allocations AS allocation
		    ON allocation.withdrawal_id = withdrawal.id
		   AND allocation.blockchain_id = withdrawal.blockchain_id
		  JOIN signed_transaction_intents AS intent
		    ON intent.evm_nonce_allocation_id = allocation.id
		   AND intent.withdrawal_id = withdrawal.id
		   AND intent.protocol = 'evm'
		  JOIN chain_blocks AS confirmed_block
		    ON confirmed_block.blockchain_id = withdrawal.blockchain_id
		   AND confirmed_block.status = 'canonical'
		   AND confirmed_block.position = evm_confirmed_position(withdrawal.blockchain_id)
		 WHERE withdrawal.blockchain_id IN ?
		   AND ((withdrawal.status = 'signing' AND allocation.status = 'reconciliation_required') OR
		        (withdrawal.status = 'broadcast' AND allocation.status = 'broadcast' AND EXISTS (
		            SELECT 1
		              FROM outbound_reconciliation_cases AS flag
		             WHERE flag.signed_transaction_intent_id = intent.id
		               AND flag.reason_code = ?)) OR
		        -- Linked, then a reorg took the block: its open case says the bytes are off chain.
		        (withdrawal.status = 'confirming' AND allocation.status = 'broadcast' AND EXISTS (
		            SELECT 1
		              FROM outbound_canonical_reorg_cases AS reorg_case
		             WHERE reorg_case.withdrawal_id = withdrawal.id
		               AND reorg_case.status <> 'resolved')))
		   AND NOT evm_nonce_consumed_elsewhere(
		       withdrawal.blockchain_id, allocation.address, allocation.nonce, intent.tx_hash)
		   AND NOT EXISTS (
		       SELECT 1
		         FROM chain_transactions AS landed
		        WHERE landed.blockchain_id = withdrawal.blockchain_id
		          AND landed.tx_hash = intent.tx_hash
		          AND landed.state <> 'reverted'
		   )
		 ORDER BY random()
		 LIMIT ?
	`, allowed, consumedPayoutCode, evictedPayoutBatch).Scan(&payouts).Error; err != nil {
		return nil, fmt.Errorf("find signed EVM withdrawals a consumed nonce may end: %w", err)
	}
	return payouts, nil
}

// Records the node's nonce at the confirmed block once it proves a stuck payout's nonce taken. Nothing moves:
// failing the payout is a person's call, through ops.FailConsumedPayout.
func (w *Worker) proveConsumedPayoutNonces(ctx context.Context) error {
	payouts, err := w.store.consumedPayoutCandidates(ctx, w.networkIDs)
	if err != nil {
		return err
	}
	for _, payout := range payouts {
		network, ok := w.networks[payout.BlockchainID]
		if !ok {
			continue
		}
		readContext, cancelRead := context.WithTimeout(ctx, w.observationTimeout)
		accountNonce, consumed, err := payout.Consumed(readContext, network.Node)
		cancelRead()
		if err != nil {
			// A node that cannot answer one payout cannot answer the next; the next tick tries again.
			return &nodeRequestError{"read the EVM treasury nonce at the confirmed block", err}
		}
		if !consumed {
			continue
		}
		if err := RecordNonceConsumption(w.store.db.WithContext(ctx), payout, accountNonce,
			network.Provider, w.owner); err != nil {
			return err
		}
	}
	return nil
}
