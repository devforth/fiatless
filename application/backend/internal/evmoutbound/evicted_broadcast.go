package evmoutbound

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/applog"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/google/uuid"
)

// Enough to cover a burst of stuck payouts in one tick; the order is random, so none is starved.
const evictedPayoutBatch = 16

var errPersistedBytesMismatch = errors.New("persisted EVM withdrawal bytes do not decode to their own identity")

// Log-safe: a raw RPC error can carry the provider URL; errors.Is/As still reach the cause.
type nodeRequestError struct {
	operation string
	cause     error
}

func (e *nodeRequestError) Error() string { return e.operation + ": EVM node request failed" }

func (e *nodeRequestError) Unwrap() error { return e.cause }

// A broadcast payout the chain does not hold yet, with the canonical block its nonce is read at.
type broadcastPayoutCheck struct {
	WithdrawalID  uuid.UUID `gorm:"column:withdrawal_id"`
	IntentID      uuid.UUID `gorm:"column:intent_id"`
	BlockchainID  uuid.UUID `gorm:"column:blockchain_id"`
	SourceAddress string    `gorm:"column:source_address"`
	Nonce         string    `gorm:"column:nonce"`
	TxHash        string    `gorm:"column:tx_hash"`
	WireBytes     []byte    `gorm:"column:wire_bytes"`
	AnchorHash    string    `gorm:"column:anchor_hash"`
	// Still signing with no open case owning it, or settled and off chain: sent again, never flagged.
	NoFlag bool `gorm:"column:no_flag"`
}

// Payouts broadcast longer than olderThan ago whose exact hash no canonical transaction carries: a linked or settled
// one is there only once a reorg reverted its transaction. A payout reported failed is never sent again, nor a held
// payment's failed send, whose shop was asked again; a failed sweep or gas top-up, which nobody was told of, is.
func (s *Store) broadcastPayoutsNotLanded(
	ctx context.Context,
	networkIDs []uuid.UUID,
	olderThan time.Duration,
) ([]broadcastPayoutCheck, error) {
	allowed, err := normalizeReconciliationNetworkAllowlist(networkIDs)
	if err != nil {
		return nil, err
	}
	var payouts []broadcastPayoutCheck
	if err := s.db.WithContext(ctx).Raw(`
		SELECT withdrawal.id AS withdrawal_id,
		       intent.id AS intent_id,
		       withdrawal.blockchain_id,
		       allocation.address AS source_address,
		       allocation.nonce::text AS nonce,
		       intent.tx_hash,
		       intent.signed_transaction_bytes AS wire_bytes,
		       checkpoint.last_block_hash AS anchor_hash,
		       withdrawal.settled AS no_flag
		  FROM (
		       SELECT live.*, FALSE AS settled FROM withdrawals AS live
		        WHERE live.blockchain_id IN ? AND live.status IN ('broadcast', 'confirming')
		       UNION ALL
		       SELECT settled.*, TRUE FROM `+outbound.TakenByReorg("blockchain_id IN ?", "settled")+`
		        WHERE settled.status = 'confirmed'
		           OR settled.status = 'failed' AND settled.kind <> 'payout' AND settled.payment_hold_id IS NULL
		       ) AS withdrawal
		 -- By key alone (OFFSET 0): without statistics it read every signed transaction.
		 CROSS JOIN LATERAL (
		       SELECT * FROM signed_transaction_intents
		        WHERE withdrawal_id = withdrawal.id AND blockchain_id = withdrawal.blockchain_id
		          AND tx_hash = withdrawal.tx_hash OFFSET 0) AS intent
		 CROSS JOIN LATERAL (
		       SELECT * FROM evm_nonce_allocations
		        WHERE id = intent.evm_nonce_allocation_id AND withdrawal_id = withdrawal.id
		          AND blockchain_id = withdrawal.blockchain_id OFFSET 0) AS allocation
		  JOIN chain_sync_checkpoints AS checkpoint
		    ON checkpoint.blockchain_id = withdrawal.blockchain_id
		   AND checkpoint.stream = 'live:evm:canonical:v1'
		   AND `+sqlfrag.HealthyCheckpoint+`
		 WHERE allocation.status = CASE WHEN withdrawal.settled THEN 'confirmed' ELSE 'broadcast' END
		   AND intent.protocol = 'evm'
		   AND withdrawal.broadcast_at <= clock_timestamp() - (? * INTERVAL '1 microsecond')
		   AND NOT `+outbound.OnChain("withdrawal.blockchain_id", "intent.tx_hash")+`
		 ORDER BY random()
		 LIMIT ?
	`, allowed, allowed, allowed, olderThan.Microseconds(), evictedPayoutBatch).Scan(&payouts).Error; err != nil {
		return nil, fmt.Errorf("find broadcast EVM withdrawals not on chain: %w", err)
	}
	return payouts, nil
}

// Payouts in reconciliation no open case owns any more, escalated or closed by hand, their bytes not on chain.
// Invalid evidence stays the operator's.
func (s *Store) unownedSigningPayouts(ctx context.Context, networkIDs []uuid.UUID) ([]broadcastPayoutCheck, error) {
	allowed, err := normalizeReconciliationNetworkAllowlist(networkIDs)
	if err != nil {
		return nil, err
	}
	var payouts []broadcastPayoutCheck
	if err := s.db.WithContext(ctx).Raw(`
		SELECT withdrawal.id AS withdrawal_id,
		       intent.id AS intent_id,
		       withdrawal.blockchain_id,
		       allocation.address AS source_address,
		       allocation.nonce::text AS nonce,
		       intent.tx_hash,
		       intent.signed_transaction_bytes AS wire_bytes,
		       checkpoint.last_block_hash AS anchor_hash,
		       TRUE AS no_flag
		  FROM withdrawals AS withdrawal
		  JOIN signed_transaction_intents AS intent
		    ON intent.withdrawal_id = withdrawal.id
		   AND intent.blockchain_id = withdrawal.blockchain_id
		  JOIN evm_nonce_allocations AS allocation
		    ON allocation.id = intent.evm_nonce_allocation_id
		   AND allocation.withdrawal_id = withdrawal.id
		   AND allocation.blockchain_id = withdrawal.blockchain_id
		  JOIN chain_sync_checkpoints AS checkpoint
		    ON checkpoint.blockchain_id = withdrawal.blockchain_id
		   AND checkpoint.stream = 'live:evm:canonical:v1'
		   AND `+sqlfrag.HealthyCheckpoint+`
		 WHERE withdrawal.blockchain_id IN ?
		   AND withdrawal.status = 'signing'
		   AND allocation.status = 'reconciliation_required'
		   AND intent.protocol = 'evm'
		   AND EXISTS (
		       SELECT 1
		         FROM outbound_reconciliation_cases AS reconciliation
		        WHERE reconciliation.signed_transaction_intent_id = intent.id
		          AND reconciliation.status IN ('operator_attention', 'resolved', 'cancelled')
		   )
		   AND NOT EXISTS (
		       SELECT 1
		         FROM outbound_reconciliation_cases AS reconciliation
		        WHERE reconciliation.signed_transaction_intent_id = intent.id
		          AND reconciliation.attention_reason_code IN ?
		   )
		   AND NOT EXISTS (
		       SELECT 1
		         FROM chain_transactions AS landed
		        WHERE landed.blockchain_id = withdrawal.blockchain_id
		          AND landed.tx_hash = intent.tx_hash
		          AND landed.state <> 'reverted'
		   )
		 ORDER BY random()
		 LIMIT ?
	`, allowed, unadoptableAttentionCodes, evictedPayoutBatch).Scan(&payouts).Error; err != nil {
		return nil, fmt.Errorf("find EVM withdrawals no open case owns: %w", err)
	}
	return payouts, nil
}

// The persisted bytes decode to the payout's own hash, sender and nonce, or they are not sent.
func (payout broadcastPayoutCheck) transaction() (*types.Transaction, common.Address, error) {
	var signed types.Transaction
	if err := signed.UnmarshalBinary(payout.WireBytes); err != nil ||
		strings.ToLower(signed.Hash().Hex()) != payout.TxHash || signed.ChainId() == nil {
		return nil, common.Address{}, errPersistedBytesMismatch
	}
	sender, err := types.Sender(types.LatestSignerForChainID(signed.ChainId()), &signed)
	nonce, nonceErr := strconv.ParseUint(payout.Nonce, 10, 64)
	if err != nil || nonceErr != nil || strings.ToLower(sender.Hex()) != payout.SourceAddress ||
		signed.Nonce() != nonce {
		return nil, common.Address{}, errPersistedBytesMismatch
	}
	return &signed, sender, nil
}

func (payout broadcastPayoutCheck) notSentAgain(reason string) {
	applog.L().Warn("a signed EVM withdrawal off the chain is not sent again", "withdrawal_id", payout.WithdrawalID,
		"tx_hash", payout.TxHash, "reason", reason)
}

// A payout the node no longer knows, whose nonce is unconsumed at the scanner's block, is sent again byte for byte.
// One no block takes at its fee, or whose nonce another transaction took, is flagged for an operator instead.
func (w *Worker) rebroadcastEvictedPayouts(ctx context.Context) error {
	payouts, err := w.store.broadcastPayoutsNotLanded(ctx, w.networkIDs, w.retryDelay)
	if err != nil {
		return err
	}
	unowned, err := w.store.unownedSigningPayouts(ctx, w.networkIDs)
	if err != nil {
		return err
	}
	// A node that cannot answer one payout cannot answer the next on its network; the next tick tries again.
	return outbound.EachNetwork(append(payouts, unowned...),
		func(payout broadcastPayoutCheck) uuid.UUID { return payout.BlockchainID },
		func(payout broadcastPayoutCheck) error {
			network, ok := w.networks[payout.BlockchainID]
			if !ok {
				return nil
			}
			return w.recoverBroadcastPayout(ctx, network, payout)
		})
}

func (w *Worker) recoverBroadcastPayout(ctx context.Context, network Network, payout broadcastPayoutCheck) error {
	signed, sender, err := payout.transaction()
	if err != nil {
		// Signing verified these bytes; a row that no longer decodes is an operator's, not the lane's.
		return nil
	}
	readContext, cancelRead := context.WithTimeout(ctx, w.observationTimeout)
	defer cancelRead()
	_, pending, lookupErr := network.Node.TransactionByHash(readContext, signed.Hash())
	// Mined: the scanner records it and settlement takes it from there.
	if lookupErr == nil && !pending {
		return nil
	}
	held := lookupErr == nil
	if !held && !errors.Is(lookupErr, ethereum.NotFound) {
		return &nodeRequestError{"look up a broadcast EVM withdrawal", lookupErr}
	}
	if !held {
		nonce, err := NonceAtCanonicalBlock(readContext, network.Node, sender, common.HexToHash(payout.AnchorHash))
		if err != nil {
			return &nodeRequestError{"read the EVM treasury nonce at the scanner's block", err}
		}
		// The scanner has this block and not our hash: the nonce went to another transaction.
		if nonce > signed.Nonce() {
			if payout.NoFlag {
				payout.notSentAgain("another transaction took its nonce")
				return nil
			}
			return w.store.flagPayout(ctx, payout, w.owner, consumedPayoutCode)
		}
	}
	head, err := network.Node.HeaderByNumber(readContext, nil)
	if err != nil || head == nil {
		return &nodeRequestError{"read the EVM head base fee", err}
	}
	cancelRead()
	if head.BaseFee != nil && signed.GasFeeCap().Cmp(head.BaseFee) < 0 {
		if payout.NoFlag {
			payout.notSentAgain("its fee cap is below the network's base fee")
			return nil
		}
		return w.store.flagPayout(ctx, payout, w.owner, underpricedPayoutCode)
	}
	if held {
		return nil
	}

	sendContext, cancelSend := context.WithTimeout(ctx, w.broadcastTimeout)
	defer cancelSend()
	providerHash, err := network.Node.SendRawTransaction(sendContext, payout.WireBytes)
	// A JSON-RPC error is the node's answer about these bytes, not an outage: the next payout still goes out.
	if refusal, ok := errors.AsType[gethrpc.Error](err); ok {
		applog.L().Warn("the node refused an evicted EVM withdrawal's bytes",
			"withdrawal_id", payout.WithdrawalID, "tx_hash", payout.TxHash,
			"code", refusal.ErrorCode(), "reason", refusal.Error())
		return nil
	}
	if err != nil {
		return &nodeRequestError{"send an evicted EVM withdrawal again", err}
	}
	if strings.ToLower(providerHash.Hex()) != payout.TxHash {
		return errors.New("the node acknowledged a resent EVM withdrawal under another hash")
	}
	return nil
}
