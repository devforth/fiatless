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

// ProtocolExecutionFailed is the failure code an included-but-failed
// withdrawal takes. validate_project_asset_posting_reference admits a fee
// posting on a `failed` withdrawal only with exactly this code; what the chain
// said belongs in the message.
const ProtocolExecutionFailed = "protocol_execution_failed"

// FeeNotCharged releases a network_fee hold when the chain recorded a fee of
// zero -- ordinary on Tron, where staked or free bandwidth pays for a transfer.
// A posting of zero is refused by the ledger and there is nothing to post; on
// Nile a free payout sat in `broadcast` with both holds active while settlement
// refused the zero eleven cycles in a row.
const FeeNotCharged = "fee_not_charged"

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
// signed intent's hash (decisive where one signing per withdrawal is live;
// Bitcoin's retries share coins, so its settlement is its own). `succeeded IS
// NOT NULL` asks only for a verdict: reading the verdict in the predicate
// would leave every failed inclusion unsettleable forever.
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
		// Link before posting: validate_project_asset_posting_reference reads
		// the transaction through withdrawal.chain_transaction_id.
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
		// The project must be able to see the transaction its money went into.
		if err := LinkWithdrawalProjectRole(tx, s.lane.Name,
			candidate.ProjectID, candidate.TransactionID, candidate.BlockchainID, now); err != nil {
			return err
		}
		if err := s.settleHolds(tx, candidate, owner, now); err != nil {
			return err
		}
		return s.finishWithdrawal(tx, candidate, failureMessage, now)
	})
}

// LinkWithdrawalProjectRole makes the transaction a withdrawal's money went
// into visible to its project. Idempotent: the primary key
// (project_id, chain_transaction_id, role) makes a repeat a no-op, and the
// composite foreign key pins blockchain_id to the transaction's, so the row
// that exists once this returns is the one asked for. The Bitcoin and EVM
// lanes settle on their own and link through here.
func LinkWithdrawalProjectRole(
	tx *gorm.DB, lane string, projectID, transactionID, blockchainID uuid.UUID, now time.Time,
) error {
	role := models.ProjectChainTransactionRole{
		ProjectID: projectID, ChainTransactionID: transactionID, BlockchainID: blockchainID,
		Role: models.ProjectTransactionSourceWithdrawal, CreatedAt: now,
	}
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).
		Omit(clause.Associations).Create(&role).Error; err != nil {
		return fmt.Errorf("link the %s withdrawal project role: %w", lane, err)
	}
	return nil
}

// finishWithdrawal takes the withdrawal to the terminal state the result says
// it reached. succeeded = FALSE is a verdict: included, charged, moved
// nothing. `failed` is terminal because the failure consumed the sequence,
// window or fee, so a retry would be a new payment; the principal is released
// instead.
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
// scanner recorded. When the transaction failed only the fee posts (a failed
// inclusion still burned it); every other hold is released, since the
// principal never left and a rolled-back create never funded an account.
// validate_project_asset_posting_reference refuses either posting anyway.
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
			// The held amount: rent is not part of chain_transactions.fee.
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
		if hold.Purpose == "network_fee" {
			if fee, feeErr := ledger.ParseExactAmount(amountText); feeErr == nil && fee.IsZero() {
				released := tx.Exec(`
					UPDATE withdrawal_reservations
					   SET status = 'released', release_reason_code = ?, released_by = ?,
					       terminal_at = ?, updated_at = ?
					 WHERE id = ? AND status = 'active' AND purpose = 'network_fee'
				`, FeeNotCharged, owner, now, now, hold.ID)
				if released.Error != nil {
					return fmt.Errorf("release the free %s network_fee hold: %w", s.lane.Name, released.Error)
				}
				if released.RowsAffected != 1 {
					return ErrStateConflict
				}
				continue
			}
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
