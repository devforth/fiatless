package tronoutbound

import (
	"context"
	"errors"
	"fmt"
	"time"

	"fiatless/internal/ledger"
	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ErrNothingToSettle is the ordinary idle outcome.
var ErrNothingToSettle = errors.New("no Tron withdrawal is ready to settle")

// settlementCandidate is one broadcast withdrawal whose signed transaction has
// been observed on chain.
type settlementCandidate struct {
	WithdrawalID  uuid.UUID `gorm:"column:withdrawal_id"`
	ProjectID     uuid.UUID `gorm:"column:project_id"`
	BlockchainID  uuid.UUID `gorm:"column:blockchain_id"`
	TransactionID uuid.UUID `gorm:"column:transaction_id"`
	TxHash        string    `gorm:"column:tx_hash"`
	FeeText       string    `gorm:"column:fee"`
	Succeeded     bool      `gorm:"column:succeeded"`
}

// SettleNext posts the ledger side of one settled Tron withdrawal.
//
// # Why this existed nowhere until now
//
// The lane could sign and broadcast, and then stopped. Its principal and
// network-fee holds stayed active forever, which is not merely untidy: an active
// hold is subtracted from the project's spendable balance, so every completed
// withdrawal permanently reduced what the project could spend by the amount it
// had already sent. And it could not have worked before migration 45 — the
// settlement validator refused a network-fee posting on any chain that was not
// EVM, so this path was unreachable even if it had been written.
//
// # Why the txid is a sufficient key here, unlike on Bitcoin
//
// Tron refuses a second signing while the first can still be included, so at most
// one intent per withdrawal is ever live and the hash it carries is the only
// transaction that can land. Bitcoin cannot key on a hash — its retries share the
// coins and an EARLIER attempt may be the one that confirms — but Tron's
// single-send rule makes the hash unambiguous.
func (s *Store) SettleNext(ctx context.Context, owner string) error {
	if s == nil || s.db == nil || ctx == nil || owner == "" {
		return ErrInvalidStore
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		candidate, err := claimTronSettlement(tx)
		if err != nil {
			return err
		}
		now, err := databaseTime(tx)
		if err != nil {
			return err
		}

		// LINK BEFORE POSTING. validate_project_asset_posting_reference reads the
		// transaction through withdrawal.chain_transaction_id, so a posting
		// written first sees no transaction and is refused for a reason that
		// names none of this.
		linked := tx.Exec(`
			UPDATE withdrawals
			   SET status = 'confirming', chain_transaction_id = ?, tx_hash = ?,
			       updated_at = ?
			 WHERE id = ? AND status IN ('broadcast', 'confirming')
		`, candidate.TransactionID, candidate.TxHash, now, candidate.WithdrawalID)
		if linked.Error != nil {
			return fmt.Errorf("link the Tron withdrawal to its transaction: %w", linked.Error)
		}
		if linked.RowsAffected != 1 {
			return ErrStateConflict
		}
		if err := ensureTronWithdrawalVisibility(tx, candidate, now); err != nil {
			return err
		}
		if err := settleTronHolds(tx, candidate, owner, now); err != nil {
			return err
		}
		result := tx.Exec(`
			UPDATE withdrawals
			   SET status = 'confirmed', completed_at = ?, updated_at = ?
			 WHERE id = ? AND status = 'confirming'
		`, now, now, candidate.WithdrawalID)
		if result.Error != nil {
			return fmt.Errorf("confirm the Tron withdrawal: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrStateConflict
		}
		return nil
	})
}

// claimTronSettlement takes one withdrawal whose signed transaction is confirmed.
//
// It joins through signed_transaction_intents rather than withdrawals.tx_hash:
// the intent is immutable, so it is evidence of what this system actually signed,
// while tx_hash is a mutable convenience column.
func claimTronSettlement(tx *gorm.DB) (settlementCandidate, error) {
	var candidate settlementCandidate
	result := tx.Raw(`
		SELECT withdrawal.id AS withdrawal_id,
		       withdrawal.project_id,
		       withdrawal.blockchain_id,
		       transaction.id AS transaction_id,
		       transaction.tx_hash,
		       transaction.fee::text AS fee,
		       transaction.succeeded
		  FROM withdrawals AS withdrawal
		  JOIN signed_transaction_intents AS intent
		    ON intent.withdrawal_id = withdrawal.id
		   AND intent.blockchain_id = withdrawal.blockchain_id
		   AND intent.protocol = 'tron'
		  JOIN chain_transactions AS transaction
		    ON transaction.blockchain_id = withdrawal.blockchain_id
		   AND transaction.tx_hash = intent.tx_hash
		   AND transaction.state = 'confirmed'
		 WHERE withdrawal.status IN ('broadcast', 'confirming')
		   AND transaction.succeeded IS NOT NULL
		   AND transaction.fee IS NOT NULL
		   AND EXISTS (
		       SELECT 1 FROM withdrawal_reservations AS hold
		        WHERE hold.withdrawal_id = withdrawal.id
		          AND hold.status = 'active'
		   )
		 ORDER BY intent.signing_generation DESC
		 LIMIT 1
		   FOR UPDATE OF withdrawal SKIP LOCKED
	`).Scan(&candidate)
	if result.Error != nil {
		return settlementCandidate{}, fmt.Errorf("claim a Tron settlement: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return settlementCandidate{}, ErrNothingToSettle
	}
	return candidate, nil
}

func ensureTronWithdrawalVisibility(
	tx *gorm.DB, candidate settlementCandidate, now time.Time,
) error {
	role := models.ProjectChainTransactionRole{
		ProjectID: candidate.ProjectID, ChainTransactionID: candidate.TransactionID,
		BlockchainID: candidate.BlockchainID,
		Role:         models.ProjectTransactionSourceWithdrawal, CreatedAt: now,
	}
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).
		Omit(clause.Associations).Create(&role).Error; err != nil {
		return fmt.Errorf("link the Tron withdrawal project role: %w", err)
	}
	return nil
}

// settleTronHolds converts every active hold into a posting.
//
// The network fee is posted at the fee the SCANNER recorded, not at the ceiling
// that was held. Tron charges bandwidth and energy against what a transaction
// actually consumed, so the held maximum is nearly always higher — and the
// difference belongs to the project, because it was never spent. The settlement
// validator enforces this equality independently, which is what makes posting
// the held figure impossible rather than merely wrong.
func settleTronHolds(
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
		return fmt.Errorf("lock the Tron withdrawal holds: %w", err)
	}
	if len(holds) == 0 {
		return ErrStateConflict
	}

	for _, hold := range holds {
		amountText := hold.Amount
		role := models.ProjectAssetPostingRolePrincipal
		if hold.Purpose == "network_fee" {
			role = models.ProjectAssetPostingRoleNetworkFee
			amountText = candidate.FeeText
		}
		amount, err := ledger.ParseExactAmount(amountText)
		if err != nil || amount.IsZero() {
			return fmt.Errorf("invalid settled Tron %s amount %q", hold.Purpose, amountText)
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
			return fmt.Errorf("append the Tron %s posting: %w", hold.Purpose, err)
		}
		result := tx.Exec(`
			UPDATE withdrawal_reservations
			   SET status = 'consumed', settlement_posting_id = ?,
			       terminal_at = ?, updated_at = ?
			 WHERE id = ? AND status = 'active'
		`, postingID, now, now, hold.ID)
		if result.Error != nil {
			return fmt.Errorf("consume the Tron %s hold: %w", hold.Purpose, result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrStateConflict
		}
	}
	return nil
}

// SettleNext is the worker's settlement step. Nothing-to-settle is the ordinary
// idle outcome, not a fault, so it is absorbed here rather than logged as an
// error on every quiet cycle.
func (w *Worker) SettleNext(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidWorker
	}
	err := w.store.SettleNext(ctx, w.config.Owner)
	if errors.Is(err, ErrNothingToSettle) {
		return nil
	}
	return err
}
