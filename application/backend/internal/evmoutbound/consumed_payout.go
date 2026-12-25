package evmoutbound

import (
	"context"
	"fmt"

	"github.com/devforth/fiatless/application/backend/internal/outbound"

	"github.com/google/uuid"
)

// A signed payout not on chain whose nonce may have gone elsewhere: in reconciliation, broadcast and already
// flagged as consumed at the scanner's block, or reorged out after it was linked. Read at the confirmed block, where
// a full node keeps state; the proof counts once that block sinks below the deepest reorg the scanner follows, so a
// payout with one at a block still canonical waits, and one a rewind orphaned is read again.
func (s *Store) consumedPayoutCandidates(
	ctx context.Context, networkIDs []uuid.UUID, reorgDepth uint64,
) ([]ConsumedNonceCheck, error) {
	allowed, err := normalizeReconciliationNetworkAllowlist(networkIDs)
	if err != nil {
		return nil, err
	}
	var payouts []ConsumedNonceCheck
	if err := s.db.WithContext(ctx).Raw(`
		SELECT withdrawal.blockchain_id,
		       allocation.address AS source_address,
		       allocation.nonce::text AS nonce,
		       confirmed.id AS block_id,
		       confirmed.position AS block_position,
		       confirmed.block_hash,
		       ?::bigint AS reorg_depth
		  FROM (
		       SELECT live.* FROM withdrawals AS live
		        WHERE live.blockchain_id IN ? AND live.status IN ('signing', 'broadcast')
		       UNION ALL
		       -- Linked or settled, then a reorg took the block.
		       SELECT linked.* FROM `+outbound.TakenByReorg("blockchain_id IN ?", "linked")+`
		        WHERE linked.status = 'confirming' OR linked.kind = 'payout' AND linked.status IN ('confirmed', 'failed')
		       ) AS withdrawal
		  JOIN evm_nonce_allocations AS allocation
		    ON allocation.withdrawal_id = withdrawal.id
		   AND allocation.blockchain_id = withdrawal.blockchain_id
		  JOIN signed_transaction_intents AS intent
		    ON intent.evm_nonce_allocation_id = allocation.id
		   AND intent.withdrawal_id = withdrawal.id
		   AND intent.protocol = 'evm'
		 CROSS JOIN LATERAL (
		       SELECT block.id, block.position, block.block_hash FROM chain_blocks AS block
		        WHERE block.blockchain_id = withdrawal.blockchain_id AND block.status = 'canonical'
		          AND block.position = evm_confirmed_position(withdrawal.blockchain_id) OFFSET 0) AS confirmed
		 WHERE ((withdrawal.status = 'signing' AND allocation.status = 'reconciliation_required') OR
		        (withdrawal.status = 'broadcast' AND allocation.status = 'broadcast' AND EXISTS (
		            SELECT 1
		              FROM outbound_reconciliation_cases AS flag
		             WHERE flag.signed_transaction_intent_id = intent.id
		               AND flag.reason_code = ?)) OR
		        (withdrawal.status = 'confirming' AND allocation.status = 'broadcast') OR
		        (withdrawal.status IN ('confirmed', 'failed') AND allocation.status = 'confirmed'))
		   AND NOT EXISTS (
		       SELECT 1
		         FROM evm_nonce_consumption_proofs AS proof
		         JOIN chain_blocks AS block
		           ON block.id = proof.block_id AND block.blockchain_id = proof.blockchain_id
		          AND block.position = proof.block_position AND block.block_hash = proof.block_hash
		          AND block.status = 'canonical'
		        WHERE proof.blockchain_id = withdrawal.blockchain_id AND proof.address = lower(allocation.address)
		          AND proof.nonce = allocation.nonce AND proof.followed_reorg_depth > 0
		          AND NOT EXISTS (
		              SELECT 1 FROM evm_nonce_proof_retirements AS retired WHERE retired.proof_id = proof.id)
		   )
		   AND NOT `+outbound.OnChain("withdrawal.blockchain_id", "intent.tx_hash")+`
		 ORDER BY random()
		 LIMIT ?
	`, int64(reorgDepth), allowed, allowed, consumedPayoutCode, evictedPayoutBatch). //nolint:gosec // G115: NewWorkerWithConfig held it to MaxInt64
		Scan(&payouts).Error; err != nil {
		return nil, fmt.Errorf("find signed EVM withdrawals a consumed nonce may end: %w", err)
	}
	return payouts, nil
}

// Records the node's nonce at the proof block once it proves a stuck payout's nonce taken. Nothing moves:
// failing the payout is a person's call, through ops.FailConsumedPayout.
func (w *Worker) proveConsumedPayoutNonces(ctx context.Context) error {
	payouts, err := w.store.consumedPayoutCandidates(ctx, w.networkIDs, w.reorgDepth)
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
