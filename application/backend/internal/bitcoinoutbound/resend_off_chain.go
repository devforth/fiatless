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
const offChainBatch = 16

// A payout's or a consolidation's signed version, by the id of what signed it.
type offChainSend struct {
	ID     uuid.UUID `gorm:"column:id"`
	TxID   string    `gorm:"column:tx_hash"`
	Wire   []byte    `gorm:"column:signed_transaction_bytes"`
	Digest []byte    `gorm:"column:signed_transaction_sha256"`
}

// Payouts a reorg took off the chain with every version they signed, from the network's few reverted transactions, each
// step by key alone (OFFSET 0). One reported failed is not among them.
func (s *Store) offChainPayouts(ctx context.Context, networkIDs []uuid.UUID) ([]offChainSend, error) {
	var payouts []offChainSend
	if err := s.db.WithContext(ctx).Raw(`
		SELECT withdrawal.id, signed.tx_hash, signed.signed_transaction_bytes,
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
		 LIMIT ?`, networkIDs, offChainBatch).Scan(&payouts).Error; err != nil {
		return nil, fmt.Errorf("find the Bitcoin payouts a reorg took off the chain: %w", err)
	}
	return payouts, nil
}

// The same for consolidations that confirmed, by the version that did: its deposits' coins are spent for ever, so no
// later run takes them. An unconfirmed one's lane sends it again itself.
func (s *Store) offChainSweeps(ctx context.Context, networkIDs []uuid.UUID) ([]offChainSend, error) {
	var runs []offChainSend
	if err := s.db.WithContext(ctx).Raw(`
		SELECT run.id, signed.txid AS tx_hash, signed.signed_transaction_bytes, signed.signed_transaction_sha256
		  FROM (SELECT blockchain_id, tx_hash FROM chain_transactions
		         WHERE blockchain_id IN ? AND state = 'reverted' OFFSET 0) AS reverted
		 CROSS JOIN LATERAL (
		       SELECT * FROM bitcoin_sweep_intents
		        WHERE blockchain_id = reverted.blockchain_id AND txid = reverted.tx_hash OFFSET 0) AS signed
		 CROSS JOIN LATERAL (
		       SELECT id, status FROM bitcoin_sweep_runs WHERE id = signed.run_id OFFSET 0) AS run
		 WHERE run.status = 'confirmed' AND `+sqlfrag.NoRecoveryHold+` AND `+sqlfrag.NoPayoutSendHold+`
		   AND NOT EXISTS (
		       SELECT 1 FROM bitcoin_sweep_intents AS version
		        WHERE version.run_id = run.id
		          AND `+outbound.OnChain("version.blockchain_id", "version.txid")+`)
		 ORDER BY random()
		 LIMIT ?`, networkIDs, offChainBatch).Scan(&runs).Error; err != nil {
		return nil, fmt.Errorf("find the Bitcoin consolidations a reorg took off the chain: %w", err)
	}
	return runs, nil
}

func (w *Worker) resendOffChain(ctx context.Context) error {
	payouts, err := w.store.offChainPayouts(ctx, w.config.NetworkIDs)
	if err != nil {
		return err
	}
	return w.sendAgain(ctx, "payout", "withdrawal_id", payouts)
}

func (w *Worker) resendOffChainSweeps(ctx context.Context) error {
	runs, err := w.store.offChainSweeps(ctx, w.config.NetworkIDs)
	if err != nil {
		return err
	}
	return w.sendAgain(ctx, "consolidation", "run", runs)
}

// Each goes out again byte for byte, under no claim and with nothing written: it spends the same coins, so it cannot
// pay twice. The node's answer changes nothing either; the next cycle sends it again until it lands.
func (w *Worker) sendAgain(ctx context.Context, kind, key string, sends []offChainSend) error {
	for _, signed := range sends {
		if digest := sha256.Sum256(signed.Wire); !bytes.Equal(digest[:], signed.Digest) {
			applog.L().Error("a reorged Bitcoin "+kind+"'s stored bytes do not match their recorded digest; they are not sent",
				key, signed.ID, "txid", signed.TxID)
			continue
		}
		outcome, _, err := w.node.SendRaw(ctx, signed.Wire)
		switch outcome {
		case SendAccepted:
		case SendRejected:
			applog.L().Warn("the Bitcoin node refused a "+kind+" a reorg took off the chain; the next cycle sends the same "+
				"bytes again", key, signed.ID, "txid", signed.TxID, "error", err)
		default:
			return fmt.Errorf("send reorged Bitcoin %s %s again: %w", kind, signed.ID, err)
		}
	}
	return nil
}
