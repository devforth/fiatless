package evmoutbound

import (
	"context"
	"errors"
	"fmt"

	"github.com/devforth/fiatless/application/backend/internal/outbound"

	"github.com/google/uuid"
)

// A signed payout not on chain whose nonce may have gone elsewhere: in reconciliation, broadcast and already
// flagged as consumed at the scanner's block or proven so, or reorged out after it was linked. Read at the confirmed
// block, where a full node keeps state; the proof counts once that block sinks below the deepest reorg the scanner
// follows. A payout with a live proof is read again at each newer confirmed block, since a door fails it on that proof.
// So are both nonces of a payout confirmed on a payment by hand that a reorg took, its own and the payment's; once it has
// failed, each is read like a nonce given up, since a repeat the payment holds waits for the proof.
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
		       ?::bigint AS reorg_depth,
		       proof.position IS NOT NULL AS proven
		  FROM (
		       SELECT live.* FROM withdrawals AS live
		        WHERE live.blockchain_id IN ? AND live.status IN ('signing', 'broadcast')
		       UNION ALL
		       -- Linked, settled or ended on a proof, then a reorg took the block.
		       SELECT linked.* FROM `+outbound.TakenByReorg("blockchain_id IN ?", "linked")+`
		        WHERE linked.status IN ('confirming', 'confirmed', 'failed')
		       ) AS withdrawal
		 -- By key alone (OFFSET 0): without statistics it read every allocation.
		 CROSS JOIN LATERAL (
		       SELECT id, address, nonce, status FROM evm_nonce_allocations
		        WHERE withdrawal_id = withdrawal.id AND blockchain_id = withdrawal.blockchain_id
		       UNION ALL
		       SELECT NULL, sender_address, (metadata ->> 'nonce')::numeric, 'replaced' FROM chain_transactions
		        WHERE id = withdrawal.chain_transaction_id AND state = 'reverted'
		          AND sender_address IS NOT NULL AND metadata ->> 'nonce' IS NOT NULL
		       OFFSET 0) AS allocation
		 CROSS JOIN LATERAL (
		       SELECT id, tx_hash FROM signed_transaction_intents
		        WHERE evm_nonce_allocation_id = allocation.id AND withdrawal_id = withdrawal.id
		          AND protocol = 'evm'
		       UNION ALL
		       SELECT NULL, withdrawal.tx_hash WHERE allocation.id IS NULL
		       OFFSET 0) AS intent
		 CROSS JOIN LATERAL (
		       SELECT block.id, block.position, block.block_hash FROM chain_blocks AS block
		        WHERE block.blockchain_id = withdrawal.blockchain_id AND block.status = 'canonical'
		          AND block.position = evm_confirmed_position(withdrawal.blockchain_id) OFFSET 0) AS confirmed
		 CROSS JOIN LATERAL (
		       SELECT min(live.block_position) AS position
		         FROM evm_nonce_consumption_proofs AS live
		         JOIN chain_blocks AS block
		           ON block.id = live.block_id AND block.blockchain_id = live.blockchain_id
		          AND block.position = live.block_position AND block.block_hash = live.block_hash
		          AND block.status = 'canonical'
		        WHERE live.blockchain_id = withdrawal.blockchain_id AND live.address = lower(allocation.address)
		          AND live.nonce = allocation.nonce AND live.followed_reorg_depth > 0
		          AND live.retired_at IS NULL) AS proof
		 WHERE ((withdrawal.status = 'signing' AND allocation.status = 'reconciliation_required') OR
		        (withdrawal.status = 'broadcast' AND allocation.status = 'broadcast' AND
		         (proof.position IS NOT NULL OR EXISTS (
		            SELECT 1
		              FROM outbound_reconciliation_cases AS flag
		             WHERE flag.signed_transaction_intent_id = intent.id
		               AND flag.reason_code = ?))) OR
		        (withdrawal.status = 'confirming' AND allocation.status = 'broadcast') OR
		        (withdrawal.status IN ('confirmed', 'failed') AND
		         -- One given up is read once more, until a proof stands again; while the payout is confirmed on a
		         -- payment a reorg took, at each newer block, since a door fails it on both proofs.
		         (allocation.status = 'confirmed' OR allocation.status = 'replaced' AND (proof.position IS NULL OR
		          withdrawal.status = 'confirmed' AND
		          NOT `+outbound.OnChain("withdrawal.blockchain_id", "withdrawal.tx_hash")+`))))
		   AND (proof.position IS NULL OR proof.position < confirmed.position)
		   AND NOT `+outbound.OnChain("withdrawal.blockchain_id", "intent.tx_hash")+`
		 ORDER BY random()
	`, int64(reorgDepth), allowed, allowed, allowed, consumedPayoutCode). //nolint:gosec // G115: NewWorkerWithConfig held it to MaxInt64
		Scan(&payouts).Error; err != nil {
		return nil, fmt.Errorf("find signed EVM withdrawals a consumed nonce may end: %w", err)
	}
	return payouts, nil
}

// Records the node's nonce at the confirmed block once it proves a stuck payout's nonce taken, and withdraws a proof a
// newer block contradicts. Nothing moves: ending the payout is a person's call, on its page.
func (w *Worker) proveConsumedPayoutNonces(ctx context.Context) error {
	payouts, err := w.store.consumedPayoutCandidates(ctx, w.networkIDs, w.reorgDepth)
	if err != nil {
		return err
	}
	type account struct {
		network, block uuid.UUID
		address        string
	}
	answers, withdrawn := make(map[account]uint64), make(map[account]bool)
	var refused []error
	// One read serves every payout of an address; a tick reads evictedPayoutBatch addresses at most, in random order.
	// A node that cannot answer one payout cannot answer the next on its network; the next tick tries again.
	err = outbound.EachNetwork(payouts,
		func(payout ConsumedNonceCheck) uuid.UUID { return payout.BlockchainID },
		func(payout ConsumedNonceCheck) error {
			network, ok := w.networks[payout.BlockchainID]
			if !ok {
				return nil
			}
			from := account{payout.BlockchainID, payout.BlockID, payout.Address}
			accountNonce, read := answers[from]
			if !read {
				if len(answers) == evictedPayoutBatch {
					return nil
				}
				readContext, cancelRead := context.WithTimeout(ctx, w.observationTimeout)
				var err error
				accountNonce, _, err = payout.Consumed(readContext, network.Node)
				cancelRead()
				if err != nil {
					return &nodeRequestError{"read the EVM treasury nonce at the confirmed block", err}
				}
				answers[from] = accountNonce
			}
			consumed, err := payout.takenBelow(accountNonce)
			if err != nil {
				return err
			}
			switch {
			case consumed && !payout.Proven:
				return RecordNonceConsumption(w.store.db.WithContext(ctx), payout, accountNonce, network.Provider, w.owner)
			case !consumed && payout.Proven && !withdrawn[from]:
				// For the whole address at once. Reported, but the network's other payouts keep their turn.
				withdrawn[from] = true
				refused = append(refused, w.withdrawConsumedPayoutProof(ctx, payout, accountNonce, network.Provider))
			}
			return nil
		})
	return errors.Join(append(refused, err)...)
}

// A 0 counts here while none of the gateway's own has landed by that block: RetireContradictedAnswers still refuses it
// once anything the address sent has.
func (w *Worker) withdrawConsumedPayoutProof(
	ctx context.Context, payout ConsumedNonceCheck, accountNonce uint64, provider string,
) error {
	db := w.store.db.WithContext(ctx)
	err := CheckOwnNonces(db, payout.BlockchainID, payout.Address, payout.BlockPosition, accountNonce)
	if below, ok := errors.AsType[*BelowOwnNoncesError](err); err != nil && (!ok || below.Own > 0) {
		return err
	}
	return RetireContradictedAnswers(db, payout.BlockchainID, payout.Address, AccountNonceAt{
		BlockID: payout.BlockID, BlockPosition: payout.BlockPosition, BlockHash: payout.BlockHash, Nonce: accountNonce,
	}, provider)
}
