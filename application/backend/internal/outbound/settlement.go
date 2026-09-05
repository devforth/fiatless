package outbound

import (
	"context"
	"fmt"
	"time"

	"fiatless/internal/ledger"
	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ProtocolExecutionFailed is the failure code an included-but-failed withdrawal
// takes, and it is not a free choice: migration 45's fee-settlement branch
// admits a `failed` withdrawal only when its failure_code is exactly this
// string, so any chain-flavoured code makes the fee posting unpostable and the
// lane cannot finish. What the chain actually said belongs in the message.
const ProtocolExecutionFailed = "protocol_execution_failed"

type settlementCandidate struct {
	WithdrawalID  uuid.UUID `gorm:"column:withdrawal_id"`
	ProjectID     uuid.UUID `gorm:"column:project_id"`
	BlockchainID  uuid.UUID `gorm:"column:blockchain_id"`
	TransactionID uuid.UUID `gorm:"column:transaction_id"`
	TxHash        string    `gorm:"column:tx_hash"`
	FeeText       string    `gorm:"column:fee"`
	Succeeded     bool      `gorm:"column:succeeded"`
}

// SettleNext posts the ledger side of one settled withdrawal, keyed on the
// signed intent's hash.
//
// The hash is decisive on a chain that admits one live signing per withdrawal
// — a nonce, an expiry, a blockhash window — so only one transaction can be
// included. Bitcoin cannot key on it: its retries share coins and an earlier
// attempt may land, which is why its settlement is its own.
//
// `succeeded IS NOT NULL` asks only that the scanner reached a VERDICT, which
// is all a claim may ask. Which verdict it reached decides confirmed versus
// failed, and that is read from the candidate below — reading it in the
// predicate would leave every failed inclusion unclaimable, and therefore
// unsettleable, forever. failureMessage is what the chain says about an
// included transaction that delivered nothing.
func (s *Store) SettleNext(ctx context.Context, owner, failureMessage string) error {
	if s == nil || s.db == nil || ctx == nil || owner == "" {
		return ErrInvalidStore
	}
	return s.transaction(ctx, func(tx *gorm.DB) error {
		var candidate settlementCandidate
		result := tx.Raw(`
			SELECT withdrawal.id AS withdrawal_id, withdrawal.project_id,
			       withdrawal.blockchain_id, transaction.id AS transaction_id,
			       transaction.tx_hash, transaction.fee::text AS fee,
			       transaction.succeeded
			  FROM withdrawals AS withdrawal
			  JOIN signed_transaction_intents AS intent
			    ON intent.withdrawal_id = withdrawal.id
			   AND intent.blockchain_id = withdrawal.blockchain_id
			   AND intent.protocol = ?
			  JOIN chain_transactions AS transaction
			    ON transaction.blockchain_id = withdrawal.blockchain_id
			   AND transaction.tx_hash = intent.tx_hash
			   AND transaction.state = 'confirmed'
			 WHERE withdrawal.status IN ('broadcast', 'confirming')
			   AND transaction.succeeded IS NOT NULL
			   AND transaction.fee IS NOT NULL
			   AND EXISTS (
			       SELECT 1 FROM withdrawal_reservations AS hold
			        WHERE hold.withdrawal_id = withdrawal.id AND hold.status = 'active'
			   )
			 ORDER BY intent.signing_generation DESC
			 LIMIT 1
			   FOR UPDATE OF withdrawal SKIP LOCKED
		`, s.lane.Protocol).Scan(&candidate)
		if result.Error != nil {
			return fmt.Errorf("claim a %s settlement: %w", s.lane.Name, result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrNothingToSettle
		}

		now, err := DatabaseTime(tx)
		if err != nil {
			return err
		}
		// LINK BEFORE POSTING. validate_project_asset_posting_reference reads
		// the transaction through withdrawal.chain_transaction_id, so a posting
		// written first sees no transaction and is refused for a reason that
		// names none of this.
		linked := tx.Exec(`
			UPDATE withdrawals
			   SET status = 'confirming', chain_transaction_id = ?, tx_hash = ?,
			       updated_at = ?
			 WHERE id = ? AND status IN ('broadcast', 'confirming')
		`, candidate.TransactionID, candidate.TxHash, now, candidate.WithdrawalID)
		if linked.Error != nil {
			return fmt.Errorf("link the %s withdrawal: %w", s.lane.Name, linked.Error)
		}
		if linked.RowsAffected != 1 {
			return ErrStateConflict
		}
		// The project must be able to SEE the transaction its money went into.
		role := models.ProjectChainTransactionRole{
			ProjectID: candidate.ProjectID, ChainTransactionID: candidate.TransactionID,
			BlockchainID: candidate.BlockchainID,
			Role:         models.ProjectTransactionSourceWithdrawal, CreatedAt: now,
		}
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).
			Omit(clause.Associations).Create(&role).Error; err != nil {
			return fmt.Errorf("link the %s withdrawal project role: %w", s.lane.Name, err)
		}
		if err := s.settleHolds(tx, candidate, owner, now); err != nil {
			return err
		}
		return s.finishWithdrawal(tx, candidate, failureMessage, now)
	})
}

// finishWithdrawal takes the withdrawal to the terminal state the RESULT says
// it reached.
//
// FALSE is a verdict: a transaction that was included, charged its fee, and
// moved nothing. Confirming it would debit the customer in full for a payment
// that never happened, and `confirmed` is terminal, so nothing downstream
// could undo it. `failed` is terminal too, and that is the point: the failure
// consumed the sequence, the window or the fee, so a retry would be an
// entirely new payment — a decision about whether to pay at all, not a
// resumption of this one. The principal is released instead, so the money is
// spendable again and an operator may raise a fresh withdrawal command knowing
// why the first did not land.
func (s *Store) finishWithdrawal(
	tx *gorm.DB, candidate settlementCandidate, failureMessage string, now time.Time,
) error {
	statement := `
		UPDATE withdrawals
		   SET status = 'confirmed', completed_at = ?, updated_at = ?
		 WHERE id = ? AND status = 'confirming'
	`
	arguments := []any{now, now, candidate.WithdrawalID}
	if !candidate.Succeeded {
		statement = `
			UPDATE withdrawals
			   SET status = 'failed', failure_code = ?, failure_message = ?,
			       failure_retryable = FALSE, completed_at = ?, updated_at = ?
			 WHERE id = ? AND status = 'confirming'
		`
		arguments = []any{ProtocolExecutionFailed, failureMessage, now, now, candidate.WithdrawalID}
	}
	result := tx.Exec(statement, arguments...)
	if result.Error != nil {
		return fmt.Errorf("finish the %s withdrawal: %w", s.lane.Name, result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrStateConflict
	}
	return nil
}

// settleHolds posts the principal at what was held and the fee at what the
// scanner recorded, which is what the settlement validator compares against.
//
// # What changes when the transaction failed
//
// Only the fee posts: a failed inclusion still burned it, and the canonical
// fee effect on the signer's own address is one canonical ingestion never
// materialises into a project posting, so this posting is the only one the
// fee ever gets. Every other hold is RELEASED: the principal never left the
// treasury, and a Solana account whose creating instruction was rolled back
// was never funded, so posting either would state a treasury balance lower
// than the chain's. Migration 45 is the referee rather than a second opinion —
// its principal branch requires withdrawal_status = 'confirmed' and its rent
// branch a confirmed, successful withdrawal, so either posting on this path
// is refused at COMMIT whatever this function intends.
func (s *Store) settleHolds(
	tx *gorm.DB, candidate settlementCandidate, owner string, now time.Time,
) error {
	var holds []struct {
		ID                    uuid.UUID `gorm:"column:id"`
		ProjectAssetAccountID uuid.UUID `gorm:"column:project_asset_account_id"`
		ChainAssetID          uuid.UUID `gorm:"column:chain_asset_id"`
		Purpose               string    `gorm:"column:purpose"`
		Amount                string    `gorm:"column:amount"`
	}
	if err := tx.Raw(`
		SELECT id, project_asset_account_id, chain_asset_id, purpose,
		       amount::text AS amount
		  FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND status = 'active'
		 ORDER BY purpose
		   FOR UPDATE
	`, candidate.WithdrawalID).Scan(&holds).Error; err != nil {
		return fmt.Errorf("lock the %s withdrawal holds: %w", s.lane.Name, err)
	}
	if len(holds) == 0 {
		return ErrStateConflict
	}
	for _, hold := range holds {
		amountText := hold.Amount
		role := models.ProjectAssetPostingRolePrincipal
		switch hold.Purpose {
		case "network_fee":
			role = models.ProjectAssetPostingRoleNetworkFee
			amountText = candidate.FeeText
		case "account_rent":
			// The held amount, not the transaction fee: rent is not part of
			// chain_transactions.fee, and what proves this posting is the
			// immutable intent that recorded the funding.
			role = models.ProjectAssetPostingRoleRent
		}
		if !candidate.Succeeded && hold.Purpose != "network_fee" {
			released := tx.Exec(`
				UPDATE withdrawal_reservations
				   SET status = 'released', release_reason_code = ?, released_by = ?,
				       terminal_at = ?, updated_at = ?
				 WHERE id = ? AND status = 'active' AND purpose = ?
			`, ProtocolExecutionFailed, owner, now, now, hold.ID, hold.Purpose)
			if released.Error != nil {
				return fmt.Errorf("release the failed %s %s hold: %w", s.lane.Name, hold.Purpose, released.Error)
			}
			if released.RowsAffected != 1 {
				return ErrStateConflict
			}
			continue
		}
		amount, err := ledger.ParseExactAmount(amountText)
		if err != nil || amount.IsZero() {
			return fmt.Errorf("invalid settled %s %s amount %q", s.lane.Name, hold.Purpose, amountText)
		}
		postingID := uuid.New()
		posting := models.ProjectAssetPosting{
			ID: postingID, ProjectAssetAccountID: hold.ProjectAssetAccountID,
			ProjectID: candidate.ProjectID, BlockchainID: candidate.BlockchainID,
			ChainAssetID: hold.ChainAssetID,
			Direction:    models.ProjectAssetPostingDirectionDebit,
			Amount:       amount, RawAmount: amount.String(),
			Role: role, SourceType: models.ProjectAssetPostingSourceWithdrawalSettlement,
			WithdrawalID: &candidate.WithdrawalID, CreatedBy: owner,
			EffectiveAt: now, CreatedAt: now,
		}
		if err := tx.Omit(clause.Associations).Create(&posting).Error; err != nil {
			return fmt.Errorf("append the %s %s posting: %w", s.lane.Name, hold.Purpose, err)
		}
		consumed := tx.Exec(`
			UPDATE withdrawal_reservations
			   SET status = 'consumed', settlement_posting_id = ?,
			       terminal_at = ?, updated_at = ?
			 WHERE id = ? AND status = 'active'
		`, postingID, now, now, hold.ID)
		if consumed.Error != nil {
			return fmt.Errorf("consume the %s %s hold: %w", s.lane.Name, hold.Purpose, consumed.Error)
		}
		if consumed.RowsAffected != 1 {
			return ErrStateConflict
		}
	}
	return nil
}
