package ops

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/outbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

var (
	ErrInvalidReorgedPayout  = errors.New("invalid request to fail a reorged payout")
	ErrReorgedPayoutNotFound = errors.New("no such payout")
	ErrReorgedPayoutStands   = errors.New("the payout is not one a reorg undid: only a confirmed payout can be failed " +
		"here, once its transaction landed again and failed, or left the chain and is proven dead")
	ErrReorgedPayoutMayLand = errors.New("the payout's transaction is out of the chain and nothing proves that it can " +
		"land no more: on Tron the proof comes once its window has closed and the scanner has read past it, on an EVM " +
		"network once another transaction is proven to hold its nonce, and the other networks have none; nothing was changed")
)

// What the merchant reads beside failed_by_operator.
const (
	reorgedOutMessage = "An operator failed this payout after a chain reorganisation removed the block that held " +
		"it, once it could no longer land; nothing reached the destination, and its amount and fee are available again."
	reorgedFailedMessage = "An operator failed this payout after a chain reorganisation ran its transaction again and " +
		"it failed; nothing reached the destination, and its amount is available again."
)

type FailReorgedPayoutRequest struct {
	WithdrawalID uuid.UUID
	Operator     string
	Reason       string
}

type FailedReorgedPayout struct {
	WithdrawalID uuid.UUID
	BlockchainID uuid.UUID
	TxHash       string
	AuditEventID uuid.UUID
	// Its transaction is back on chain as a failure, so the chain kept its fee; else the transaction is dead.
	Landed bool
}

// Fails a confirmed payout a reorg undid and reverses what it charged the ledger, once: its transaction landed again as
// a failure, or left the chain and is proven dead. The lifecycle trigger checks the same and announces payout.failed.
func FailReorgedPayout(
	ctx context.Context, db *gorm.DB, request FailReorgedPayoutRequest,
) (FailedReorgedPayout, error) {
	operator, reason := strings.TrimSpace(request.Operator), strings.TrimSpace(request.Reason)
	if db == nil || request.WithdrawalID == uuid.Nil || operator == "" {
		return FailedReorgedPayout{}, fmt.Errorf("%w: a withdrawal and an operator are required", ErrInvalidReorgedPayout)
	}
	if refusal := auditTextRefusal(operator, reason, 200); refusal != "" {
		return FailedReorgedPayout{}, fmt.Errorf("%w: %s", ErrInvalidReorgedPayout, refusal)
	}
	failed := FailedReorgedPayout{WithdrawalID: request.WithdrawalID}
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		locked := tx.Exec(`SELECT 1 FROM withdrawals WHERE id = ? AND kind = 'payout' FOR UPDATE`, request.WithdrawalID)
		if locked.Error != nil {
			return fmt.Errorf("lock the payout: %w", locked.Error)
		}
		if locked.RowsAffected != 1 {
			return ErrReorgedPayoutNotFound
		}
		// Read once the payout is locked: a landing that was following it has ended.
		var payout struct {
			BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
			TxHash       string    `gorm:"column:tx_hash"`
			Reverted     bool      `gorm:"column:reverted"`
			Dead         bool      `gorm:"column:dead"`
			LandedFailed bool      `gorm:"column:landed_failed"`
		}
		if err := tx.Raw(`
			SELECT payout.blockchain_id, settled_on.tx_hash, settled_on.state = 'reverted' AS reverted,
			       settled_on.state = 'reverted' AND (
			           (signed_sends_are_provably_absent(payout.id, payout.blockchain_id) AND EXISTS (
			               -- Tron alone, as the lifecycle trigger
			               SELECT 1 FROM signed_transaction_intents AS signed
			                WHERE signed.withdrawal_id = payout.id AND signed.protocol = 'tron')) OR EXISTS (
			               SELECT 1 FROM evm_nonce_allocations AS allocation
			                WHERE allocation.withdrawal_id = payout.id AND allocation.status = 'confirmed'
			                  AND evm_payout_nonce_consumed_elsewhere(payout.blockchain_id, allocation.address,
			                      allocation.nonce, payout.tx_hash))) AS dead,
			       settled_on.state = 'confirmed'
			           AND withdrawal_transaction_outcome(payout.id, settled_on.id) IS FALSE AS landed_failed
			  FROM withdrawals AS payout
			  JOIN chain_transactions AS settled_on ON settled_on.id = payout.chain_transaction_id
			 WHERE payout.id = ? AND payout.status = 'confirmed'`, request.WithdrawalID).Scan(&payout).Error; err != nil {
			return fmt.Errorf("read the payout's transaction: %w", err)
		}
		if payout.Reverted && !payout.Dead {
			return ErrReorgedPayoutMayLand
		}
		if !payout.Dead && !payout.LandedFailed {
			return ErrReorgedPayoutStands
		}
		failed.BlockchainID, failed.TxHash, failed.Landed = payout.BlockchainID, payout.TxHash, payout.LandedFailed

		auditID, now, err := recordAuditAt(tx, auditEntry{
			Operator: operator, Action: "withdrawal.failed_after_reorg", TargetType: "withdrawal",
			TargetID: request.WithdrawalID.String(),
			Before:   map[string]any{"status": "confirmed"},
			After:    map[string]any{"status": "failed", "failure_code": OperatorFailedCode},
			Metadata: map[string]any{"reason": reason, "tx_hash": payout.TxHash, "landed_failed": payout.LandedFailed},
		})
		if err != nil {
			return err
		}
		failed.AuditEventID = auditID
		roles := []models.LedgerPostingRole{models.LedgerPostingRolePrincipal, models.LedgerPostingRoleRent}
		message := reorgedFailedMessage
		if payout.Dead {
			roles, message = append(roles, models.LedgerPostingRoleNetworkFee), reorgedOutMessage
		}
		// A fee or rent that followed a later landing is reversed already: only a charge still standing goes back.
		if err := tx.Exec(`
			WITH RECURSIVE chain AS (
			    SELECT id FROM ledger_postings
			     WHERE withdrawal_id = ? AND source_type = 'withdrawal_settlement' AND role IN ?
			    UNION ALL
			    SELECT reversal.id FROM chain JOIN ledger_postings AS reversal ON reversal.reverses_posting_id = chain.id
			)
			INSERT INTO ledger_postings (
				id, ledger_account_id, blockchain_id, chain_asset_id, direction, amount,
				role, source_type, audit_event_id, reverses_posting_id, created_by, effective_at, created_at)
			SELECT gen_random_uuid(), standing.ledger_account_id, standing.blockchain_id, standing.chain_asset_id,
			       'credit', standing.amount, 'reversal', 'reversal', ?, standing.id, ?, ?, ?
			  FROM chain JOIN ledger_postings AS standing ON standing.id = chain.id AND standing.direction = 'debit'
			 WHERE NOT EXISTS (SELECT 1 FROM ledger_postings AS later WHERE later.reverses_posting_id = standing.id)`,
			request.WithdrawalID, roles, auditID, operator, now, now).Error; err != nil {
			return fmt.Errorf("reverse the payout's settlement: %w", err)
		}
		closed := failPayoutFrom(tx, request.WithdrawalID, "confirmed", OperatorFailedCode, message, now)
		if closed.Error != nil {
			return fmt.Errorf("fail the payout: %w", closed.Error)
		}
		if closed.RowsAffected != 1 {
			return outbound.ErrStateConflict
		}
		return nil
	})
	if err != nil {
		return FailedReorgedPayout{}, err
	}
	return failed, nil
}
