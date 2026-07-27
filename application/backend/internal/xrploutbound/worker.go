package xrploutbound

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"fiatless/internal/ledger"
	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var ErrNothingToSettle = errors.New("no XRPL withdrawal is ready to settle")

// Broadcast submits the exact signed blob and records what rippled said.
//
// # Why a failed send simply requeues, with no recovery lane
//
// Re-signing is safe here for the same reason it is on Bitcoin, by a different
// mechanism: the account SEQUENCE is a nonce the network enforces, so two
// transactions bearing it are mutually exclusive. A retry re-reads account_info,
// sees the same sequence while the first is unincluded, and signs over it —
// which migration 44 admits precisely because the chain will pick one.
//
// And if the first DID land, account_info returns a higher sequence, so the
// retry would carry a different one — which migration 44 refuses while the old
// window is still open. That refusal is the protection: it stops a second
// payment. Once the window closes the old transaction is provably dead and a new
// sequence is admitted. The schema decides all of this; the worker only requeues.
func (s *Store) Broadcast(
	ctx context.Context,
	prepared PreparedTransaction,
	retryDelay time.Duration,
	send func(context.Context, string) (SendOutcome, string, error),
) (SendOutcome, error) {
	if s == nil || s.db == nil || ctx == nil || send == nil ||
		prepared.BroadcastAttemptID == uuid.Nil {
		return "", ErrInvalidStore
	}
	outcome, reference, sendErr := send(ctx, prepared.SignedBlob())
	if sendErr != nil && outcome != SendRejected {
		outcome = SendAmbiguous
	}
	switch outcome {
	case SendAccepted, SendRejected, SendAmbiguous:
	default:
		outcome = SendAmbiguous
	}

	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		safeCode := ""
		switch outcome {
		case SendRejected:
			safeCode = "node_rejected"
		case SendAmbiguous:
			safeCode = "send_outcome_unknown"
		}
		result := tx.Exec(`
			UPDATE outbound_broadcast_attempts
			   SET status = ?, provider_reference = NULLIF(?, ''),
			       safe_error_code = NULLIF(?, ''),
			       completed_at = clock_timestamp(), updated_at = clock_timestamp()
			 WHERE id = ? AND attempt_token = ? AND status = 'started'
		`, string(outcome), reference, safeCode,
			prepared.BroadcastAttemptID, prepared.BroadcastAttemptToken)
		if result.Error != nil {
			return fmt.Errorf("record XRPL broadcast outcome: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrStateConflict
		}
		if outcome == SendAccepted {
			moved := tx.Exec(`
				UPDATE withdrawals
				   SET status = 'broadcast', tx_hash = ?, broadcast_at = clock_timestamp(),
				       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
				       updated_at = clock_timestamp()
				 WHERE id = ? AND status = 'signing' AND lease_fencing_token = ?
			`, prepared.TxHash, prepared.WithdrawalID, prepared.WithdrawalFencingToken)
			if moved.Error != nil {
				return fmt.Errorf("mark XRPL withdrawal broadcast: %w", moved.Error)
			}
			if moved.RowsAffected != 1 {
				return ErrStateConflict
			}
			return nil
		}
		requeued := tx.Exec(`
			UPDATE withdrawals
			   SET status = 'queued',
			       next_attempt_at = clock_timestamp() + make_interval(secs => ? / 1000000.0),
			       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
			       updated_at = clock_timestamp()
			 WHERE id = ? AND status = 'signing' AND lease_fencing_token = ?
		`, retryDelay.Microseconds(), prepared.WithdrawalID, prepared.WithdrawalFencingToken)
		if requeued.Error != nil {
			return fmt.Errorf("requeue the XRPL withdrawal: %w", requeued.Error)
		}
		if requeued.RowsAffected != 1 {
			return ErrStateConflict
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return outcome, nil
}

// ReleaseClaim returns a claimed withdrawal to the queue after a signing that
// never produced a transaction. Claim only matches `queued`, so without this
// every ordinary signing failure would strand the withdrawal permanently.
func (s *Store) ReleaseClaim(
	ctx context.Context, lease Lease, retryDelay time.Duration, code string,
) error {
	if s == nil || s.db == nil || ctx == nil || lease.WithdrawalID == uuid.Nil {
		return ErrInvalidStore
	}
	if strings.TrimSpace(code) == "" {
		return fmt.Errorf("%w: a safe error code is required", ErrInvalidStore)
	}
	result := s.db.WithContext(ctx).Exec(`
		UPDATE withdrawals
		   SET status = 'queued',
		       next_attempt_at = clock_timestamp() + make_interval(secs => ? / 1000000.0),
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       last_error = ?, last_error_at = clock_timestamp(),
		       updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'signing' AND lease_fencing_token = ?
	`, retryDelay.Microseconds(), code, lease.WithdrawalID, lease.FencingToken)
	if result.Error != nil {
		return fmt.Errorf("release the XRPL withdrawal claim: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrStateConflict
	}
	return nil
}

type settlementCandidate struct {
	WithdrawalID  uuid.UUID `gorm:"column:withdrawal_id"`
	ProjectID     uuid.UUID `gorm:"column:project_id"`
	BlockchainID  uuid.UUID `gorm:"column:blockchain_id"`
	TransactionID uuid.UUID `gorm:"column:transaction_id"`
	TxHash        string    `gorm:"column:tx_hash"`
	FeeText       string    `gorm:"column:fee"`
}

// SettleNext posts the ledger side of one settled XRPL withdrawal.
//
// It keys on the signed intent's hash, which is unambiguous here: migration 44
// permits at most one live sequence per withdrawal, so only one transaction can
// be included. Bitcoin cannot do this — its retries share coins and an earlier
// attempt may land — but XRPL's nonce makes the hash decisive.
func (s *Store) SettleNext(ctx context.Context, owner string) error {
	if s == nil || s.db == nil || ctx == nil || owner == "" {
		return ErrInvalidStore
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var candidate settlementCandidate
		result := tx.Raw(`
			SELECT withdrawal.id AS withdrawal_id, withdrawal.project_id,
			       withdrawal.blockchain_id, transaction.id AS transaction_id,
			       transaction.tx_hash, transaction.fee::text AS fee
			  FROM withdrawals AS withdrawal
			  JOIN signed_transaction_intents AS intent
			    ON intent.withdrawal_id = withdrawal.id
			   AND intent.blockchain_id = withdrawal.blockchain_id
			   AND intent.protocol = 'xrpl'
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
		`).Scan(&candidate)
		if result.Error != nil {
			return fmt.Errorf("claim an XRPL settlement: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrNothingToSettle
		}

		now, err := databaseTime(tx)
		if err != nil {
			return err
		}
		// Link before posting: the settlement validator reads the transaction
		// through withdrawal.chain_transaction_id.
		linked := tx.Exec(`
			UPDATE withdrawals
			   SET status = 'confirming', chain_transaction_id = ?, tx_hash = ?,
			       updated_at = ?
			 WHERE id = ? AND status IN ('broadcast', 'confirming')
		`, candidate.TransactionID, candidate.TxHash, now, candidate.WithdrawalID)
		if linked.Error != nil {
			return fmt.Errorf("link the XRPL withdrawal: %w", linked.Error)
		}
		if linked.RowsAffected != 1 {
			return ErrStateConflict
		}
		role := models.ProjectChainTransactionRole{
			ProjectID: candidate.ProjectID, ChainTransactionID: candidate.TransactionID,
			BlockchainID: candidate.BlockchainID,
			Role:         models.ProjectTransactionSourceWithdrawal, CreatedAt: now,
		}
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).
			Omit(clause.Associations).Create(&role).Error; err != nil {
			return fmt.Errorf("link the XRPL withdrawal project role: %w", err)
		}
		if err := settleHolds(tx, candidate, owner, now); err != nil {
			return err
		}
		confirmed := tx.Exec(`
			UPDATE withdrawals
			   SET status = 'confirmed', completed_at = ?, updated_at = ?
			 WHERE id = ? AND status = 'confirming'
		`, now, now, candidate.WithdrawalID)
		if confirmed.Error != nil {
			return fmt.Errorf("confirm the XRPL withdrawal: %w", confirmed.Error)
		}
		if confirmed.RowsAffected != 1 {
			return ErrStateConflict
		}
		return nil
	})
}

// settleHolds posts the principal at what was held and the fee at what the
// scanner recorded. XRPL's fee is fixed at signing, so the two normally agree —
// but the validator compares them, so the recorded one is what must be posted.
func settleHolds(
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
		return fmt.Errorf("lock the XRPL withdrawal holds: %w", err)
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
			return fmt.Errorf("invalid settled XRPL %s amount %q", hold.Purpose, amountText)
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
			return fmt.Errorf("append the XRPL %s posting: %w", hold.Purpose, err)
		}
		result := tx.Exec(`
			UPDATE withdrawal_reservations
			   SET status = 'consumed', settlement_posting_id = ?,
			       terminal_at = ?, updated_at = ?
			 WHERE id = ? AND status = 'active'
		`, postingID, now, now, hold.ID)
		if result.Error != nil {
			return fmt.Errorf("consume the XRPL %s hold: %w", hold.Purpose, result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrStateConflict
		}
	}
	return nil
}
