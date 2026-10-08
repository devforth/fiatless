package ops

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"fiatless/internal/quarantine"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const settlementRuledAction = "withdrawal.settlement_ruled"

var (
	ErrInvalidSettlementRuling = errors.New("invalid settlement ruling")
	ErrNoLandedPayout          = errors.New("the payout has no landed transaction of its own")
)

type RuleSettlementRequest struct {
	WithdrawalID uuid.UUID
	// delivered | failed
	Outcome  string
	Operator string
	// What the chain shows, and why it decides the payout.
	Reason string
}

type RuledSettlement struct {
	WithdrawalID       uuid.UUID
	BlockchainID       uuid.UUID
	ChainTransactionID uuid.UUID
	TxHash             string
	Movement           string
	Outcome            string
	AuditEventID       uuid.UUID
}

// Rules what a refused payout's own transaction did where its effects leave the transfer short or unclear; the payout's
// lane, or its reorg case, then settles it as ruled. The schema refuses a ruling on anything the chain decides itself.
func RuleSettlement(ctx context.Context, db *gorm.DB, request RuleSettlementRequest) (RuledSettlement, error) {
	operator, reason := strings.TrimSpace(request.Operator), strings.TrimSpace(request.Reason)
	if db == nil || request.WithdrawalID == uuid.Nil || operator == "" ||
		(request.Outcome != "delivered" && request.Outcome != "failed") {
		return RuledSettlement{}, fmt.Errorf(
			"%w: a withdrawal, an operator and an outcome of delivered or failed are required", ErrInvalidSettlementRuling)
	}
	if reason == "" || len(reason) > 500 || strings.IndexFunc(reason, unicode.IsControl) != -1 {
		return RuledSettlement{}, fmt.Errorf("%w: reason must be 1 to 500 printable characters",
			ErrInvalidSettlementRuling)
	}
	ruled := RuledSettlement{WithdrawalID: request.WithdrawalID, Outcome: request.Outcome}
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var landed []struct {
			BlockchainID       uuid.UUID `gorm:"column:blockchain_id"`
			ChainTransactionID uuid.UUID `gorm:"column:chain_transaction_id"`
			TxHash             string    `gorm:"column:tx_hash"`
			Movement           string    `gorm:"column:movement"`
		}
		if err := tx.Raw(`
			SELECT withdrawal.blockchain_id, landed.id AS chain_transaction_id, landed.tx_hash,
			       COALESCE(public.withdrawal_transfer_movement(withdrawal.id, landed.id), 'no verdict') AS movement
			  FROM withdrawals AS withdrawal
			  JOIN chain_transactions AS landed
			    ON landed.blockchain_id = withdrawal.blockchain_id
			 WHERE withdrawal.id = ?
			   AND landed.tx_hash IN (
			       SELECT tx_hash FROM signed_transaction_intents WHERE withdrawal_id = withdrawal.id
			       UNION SELECT txid FROM bitcoin_transaction_intents WHERE withdrawal_id = withdrawal.id)
			   -- Confirmed, or back on chain under the payout's open reorg case.
			   AND (landed.state = 'confirmed' OR (landed.state <> 'reverted' AND EXISTS (
			       SELECT 1 FROM outbound_canonical_reorg_cases AS reorg
			        WHERE reorg.withdrawal_id = withdrawal.id AND reorg.chain_transaction_id = landed.id
			          AND reorg.status <> 'resolved')))
			   FOR UPDATE OF withdrawal`, request.WithdrawalID).Scan(&landed).Error; err != nil {
			return fmt.Errorf("find the payout's transaction: %w", err)
		}
		if len(landed) != 1 {
			return fmt.Errorf("%w: %d found", ErrNoLandedPayout, len(landed))
		}
		ruled.BlockchainID, ruled.ChainTransactionID = landed[0].BlockchainID, landed[0].ChainTransactionID
		ruled.TxHash, ruled.Movement = landed[0].TxHash, landed[0].Movement
		auditID, err := recordAuditTx(tx, auditEntry{
			Operator: operator, Action: settlementRuledAction,
			TargetType: "withdrawal", TargetID: request.WithdrawalID.String(),
			After: map[string]any{"outcome": request.Outcome},
			Metadata: map[string]any{
				"reason": reason, "blockchain_id": ruled.BlockchainID.String(),
				"chain_transaction_id": ruled.ChainTransactionID.String(), "tx_hash": ruled.TxHash,
				"movement": ruled.Movement,
			},
		})
		if err != nil {
			return err
		}
		ruled.AuditEventID = auditID
		if err := tx.Exec(`
			INSERT INTO withdrawal_settlement_rulings (
				withdrawal_id, blockchain_id, chain_transaction_id, outcome, audit_event_id
			) VALUES (?, ?, ?, ?, ?)`, request.WithdrawalID, ruled.BlockchainID, ruled.ChainTransactionID,
			request.Outcome, auditID).Error; err != nil {
			return fmt.Errorf("record the ruling: %w", err)
		}
		// The ruling is what the set-aside settlement waited for.
		return quarantine.End(tx, quarantine.Payout, request.WithdrawalID)
	})
	if err != nil {
		return RuledSettlement{}, err
	}
	return ruled, nil
}
