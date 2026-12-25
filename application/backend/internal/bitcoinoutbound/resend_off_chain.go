package bitcoinoutbound

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"

	"github.com/devforth/fiatless/application/backend/internal/applog"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"

	"github.com/google/uuid"
)

// Enough for a burst in one cycle; the order is random, so none is starved.
const offChainPayoutBatch = 16

type offChainPayout struct {
	WithdrawalID uuid.UUID `gorm:"column:withdrawal_id"`
	TxID         string    `gorm:"column:tx_hash"`
	Wire         []byte    `gorm:"column:signed_transaction_bytes"`
	Digest       []byte    `gorm:"column:signed_transaction_sha256"`
}

// Payouts a reorg took off the chain with every version they signed, from the network's few reverted transactions, each
// step by key alone (OFFSET 0). One reported failed is not among them.
func (s *Store) offChainPayouts(ctx context.Context, networkIDs []uuid.UUID) ([]offChainPayout, error) {
	var payouts []offChainPayout
	if err := s.db.WithContext(ctx).Raw(`
		SELECT withdrawal.id AS withdrawal_id, signed.tx_hash, signed.signed_transaction_bytes,
		       signed.signed_transaction_sha256
		  FROM (SELECT blockchain_id, tx_hash FROM chain_transactions
		         WHERE blockchain_id IN ? AND state = 'reverted' OFFSET 0) AS reverted
		 CROSS JOIN LATERAL (
		       SELECT * FROM signed_transaction_intents
		        WHERE blockchain_id = reverted.blockchain_id AND tx_hash = reverted.tx_hash OFFSET 0) AS signed
		 CROSS JOIN LATERAL (
		       SELECT id, status, tx_hash FROM withdrawals WHERE id = signed.withdrawal_id OFFSET 0) AS withdrawal
		 WHERE withdrawal.tx_hash = signed.tx_hash AND withdrawal.status IN ('broadcast', 'confirming', 'confirmed')
		   AND `+sqlfrag.NoRecoveryHold+` AND `+sqlfrag.NoPayoutSendHold+`
		   AND NOT EXISTS (
		       SELECT 1 FROM signed_transaction_intents AS version
		        WHERE version.withdrawal_id = withdrawal.id
		          AND `+outbound.OnChain("version.blockchain_id", "version.tx_hash")+`)
		 ORDER BY random()
		 LIMIT ?`, networkIDs, offChainPayoutBatch).Scan(&payouts).Error; err != nil {
		return nil, fmt.Errorf("find the Bitcoin payouts a reorg took off the chain: %w", err)
	}
	return payouts, nil
}

// The recorded version goes out again byte for byte, under no claim and with nothing written: it spends the same coins,
// so it cannot pay twice. The node's answer changes nothing either; the next cycle sends it again until it lands.
func (w *Worker) resendOffChain(ctx context.Context) error {
	payouts, err := w.store.offChainPayouts(ctx, w.config.NetworkIDs)
	if err != nil {
		return err
	}
	for _, payout := range payouts {
		if digest := sha256.Sum256(payout.Wire); !bytes.Equal(digest[:], payout.Digest) {
			applog.L().Error("a reorged Bitcoin payout's stored bytes do not match their recorded digest; they are not sent",
				"withdrawal_id", payout.WithdrawalID, "txid", payout.TxID)
			continue
		}
		outcome, _, err := w.node.SendRaw(ctx, payout.Wire)
		switch outcome {
		case SendAccepted:
		case SendRejected:
			applog.L().Warn("the Bitcoin node refused a payout a reorg took off the chain; the next cycle sends the same "+
				"bytes again", "withdrawal_id", payout.WithdrawalID, "txid", payout.TxID, "error", err)
		default:
			return fmt.Errorf("send reorged Bitcoin payout %s again: %w", payout.WithdrawalID, err)
		}
	}
	return nil
}
