package solanaoutbound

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

// Broadcast submits the exact encoded transaction and records what the cluster
// said.
//
// # Why a failed send does NOT requeue, unlike XRPL and Bitcoin
//
// Those two can retry immediately because a retry is mutually exclusive with the
// original — a reused sequence on XRPL, shared outpoints on Bitcoin. Solana has
// neither. A retry takes a FRESH blockhash and is a second, independently
// includable transaction, so requeuing now would either be refused by migration
// 46 (leaving the withdrawal stuck with a confusing error) or, without that
// guard, pay the withdrawal twice.
//
// So the withdrawal stays in `signing` and RecoverExpired resolves it once the
// blockhash has aged out — which is definitive, because no validator will accept
// an expired blockhash from anyone.
func (s *Store) Broadcast(
	ctx context.Context,
	prepared PreparedTransaction,
	send func(context.Context, string) (SendOutcome, string, error),
) (SendOutcome, error) {
	if s == nil || s.db == nil || ctx == nil || send == nil ||
		prepared.BroadcastAttemptID == uuid.Nil {
		return "", ErrInvalidStore
	}
	outcome, reference, sendErr := send(ctx, prepared.EncodedTransaction())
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
			return fmt.Errorf("record Solana broadcast outcome: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrStateConflict
		}
		if outcome != SendAccepted {
			// Deliberately left in `signing`. See the note above: only an expired
			// blockhash makes a retry safe here.
			return nil
		}
		moved := tx.Exec(`
			UPDATE withdrawals
			   SET status = 'broadcast', tx_hash = ?, broadcast_at = clock_timestamp(),
			       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
			       updated_at = clock_timestamp()
			 WHERE id = ? AND status = 'signing' AND lease_fencing_token = ?
		`, prepared.TxHash, prepared.WithdrawalID, prepared.WithdrawalFencingToken)
		if moved.Error != nil {
			return fmt.Errorf("mark Solana withdrawal broadcast: %w", moved.Error)
		}
		if moved.RowsAffected != 1 {
			return ErrStateConflict
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return outcome, nil
}

// RecoverExpired retires one signed transaction whose blockhash has aged out and
// which never reached the chain, releasing its holds so it can be signed again.
//
// # The two things that together make this a proof
//
//  1. The cluster's block height is past last_valid_block_height, so no validator
//     will ever accept that transaction again.
//  2. No canonical chain transaction carries its hash.
//
// The second is only meaningful if the scanner has HAD THE CHANCE to record one.
// A lagging or halted scanner is silent for the same reason an absent transaction
// is, and treating that silence as proof would release holds on a payment that
// actually landed. So the checkpoint's health is part of the proof, not a
// nicety.
func (s *Store) RecoverExpired(
	ctx context.Context, owner string, networkIDs []uuid.UUID,
	currentHeight uint64, retryDelay time.Duration,
) error {
	if s == nil || s.db == nil || ctx == nil || owner == "" ||
		len(networkIDs) == 0 || currentHeight == 0 {
		return ErrInvalidStore
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var candidate struct {
			WithdrawalID uuid.UUID `gorm:"column:withdrawal_id"`
			Fence        int64     `gorm:"column:lease_fencing_token"`
		}
		result := tx.Raw(`
			SELECT withdrawal.id AS withdrawal_id, withdrawal.lease_fencing_token
			  FROM withdrawals AS withdrawal
			  JOIN solana_transaction_intents AS intent
			    ON intent.withdrawal_id = withdrawal.id
			   AND intent.blockchain_id = withdrawal.blockchain_id
			 WHERE withdrawal.blockchain_id IN ?
			   AND withdrawal.status = 'signing'
			   -- (1) every intent for this withdrawal has aged out. ALL, not any:
			   -- one still-valid blockhash means a transaction that can still land.
			   AND NOT EXISTS (
			       SELECT 1 FROM solana_transaction_intents AS live
			        WHERE live.withdrawal_id = withdrawal.id
			          AND live.last_valid_block_height >= ?
			   )
			   -- (2) nothing on chain carries any of their hashes.
			   AND NOT EXISTS (
			       SELECT 1
			         FROM signed_transaction_intents AS signed
			         JOIN chain_transactions AS transaction
			           ON transaction.blockchain_id = signed.blockchain_id
			          AND transaction.tx_hash = signed.tx_hash
			        WHERE signed.withdrawal_id = withdrawal.id
			          AND signed.protocol = 'solana'
			   )
			   -- and the scanner has had the chance to see one. Its silence is
			   -- only evidence if it is actually looking.
			   AND EXISTS (
			       SELECT 1 FROM chain_sync_checkpoints AS checkpoint
			        WHERE checkpoint.blockchain_id = withdrawal.blockchain_id
			          AND checkpoint.stream = 'live:solana:canonical:v1'
			          AND checkpoint.scanner_stale IS FALSE
			          AND checkpoint.halted_at IS NULL
			          AND checkpoint.last_successful_scan_at IS NOT NULL
			          AND checkpoint.last_successful_scan_at > clock_timestamp() - interval '2 minutes'
			   )
			 ORDER BY withdrawal.last_attempt_at
			 LIMIT 1
			   FOR UPDATE OF withdrawal SKIP LOCKED
		`, networkIDs, currentHeight).Scan(&candidate)
		if result.Error != nil {
			return fmt.Errorf("find an expired Solana transaction: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrStillLive
		}

		released := tx.Exec(`
			UPDATE withdrawal_reservations
			   SET status = 'released', release_reason_code = 'blockhash_expired_without_inclusion',
			       released_by = ?, terminal_at = clock_timestamp(), updated_at = clock_timestamp()
			 WHERE withdrawal_id = ? AND status = 'active'
		`, owner, candidate.WithdrawalID)
		if released.Error != nil {
			return fmt.Errorf("release the expired Solana holds: %w", released.Error)
		}
		requeued := tx.Exec(`
			UPDATE withdrawals
			   SET status = 'queued',
			       next_attempt_at = clock_timestamp() + make_interval(secs => ? / 1000000.0),
			       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
			       last_error = 'blockhash_expired_without_inclusion',
			       last_error_at = clock_timestamp(), updated_at = clock_timestamp()
			 WHERE id = ? AND status = 'signing' AND lease_fencing_token = ?
		`, retryDelay.Microseconds(), candidate.WithdrawalID, candidate.Fence)
		if requeued.Error != nil {
			return fmt.Errorf("requeue the expired Solana withdrawal: %w", requeued.Error)
		}
		if requeued.RowsAffected != 1 {
			return ErrStateConflict
		}
		return nil
	})
}

// SettleNext posts the ledger side of one settled Solana withdrawal.
func (s *Store) SettleNext(ctx context.Context, owner string) error {
	if s == nil || s.db == nil || ctx == nil || owner == "" {
		return ErrInvalidStore
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var candidate struct {
			WithdrawalID  uuid.UUID `gorm:"column:withdrawal_id"`
			ProjectID     uuid.UUID `gorm:"column:project_id"`
			BlockchainID  uuid.UUID `gorm:"column:blockchain_id"`
			TransactionID uuid.UUID `gorm:"column:transaction_id"`
			TxHash        string    `gorm:"column:tx_hash"`
			FeeText       string    `gorm:"column:fee"`
		}
		result := tx.Raw(`
			SELECT withdrawal.id AS withdrawal_id, withdrawal.project_id,
			       withdrawal.blockchain_id, transaction.id AS transaction_id,
			       transaction.tx_hash, transaction.fee::text AS fee
			  FROM withdrawals AS withdrawal
			  JOIN signed_transaction_intents AS intent
			    ON intent.withdrawal_id = withdrawal.id
			   AND intent.blockchain_id = withdrawal.blockchain_id
			   AND intent.protocol = 'solana'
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
			return fmt.Errorf("claim a Solana settlement: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrStillLive
		}

		now, err := databaseTime(tx)
		if err != nil {
			return err
		}
		linked := tx.Exec(`
			UPDATE withdrawals
			   SET status = 'confirming', chain_transaction_id = ?, tx_hash = ?,
			       updated_at = ?
			 WHERE id = ? AND status IN ('broadcast', 'confirming')
		`, candidate.TransactionID, candidate.TxHash, now, candidate.WithdrawalID)
		if linked.Error != nil {
			return fmt.Errorf("link the Solana withdrawal: %w", linked.Error)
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
			return fmt.Errorf("link the Solana withdrawal project role: %w", err)
		}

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
			 ORDER BY purpose FOR UPDATE
		`, candidate.WithdrawalID).Scan(&holds).Error; err != nil {
			return fmt.Errorf("lock the Solana withdrawal holds: %w", err)
		}
		if len(holds) == 0 {
			return ErrStateConflict
		}
		for _, hold := range holds {
			amountText := hold.Amount
			role := models.ProjectAssetPostingRolePrincipal
			if hold.Purpose == "network_fee" {
				role = models.ProjectAssetPostingRoleNetworkFee
				// The fee the scanner recorded, which is what the validator
				// compares against.
				amountText = candidate.FeeText
			}
			amount, err := ledger.ParseExactAmount(amountText)
			if err != nil || amount.IsZero() {
				return fmt.Errorf("invalid settled Solana %s amount %q", hold.Purpose, amountText)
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
				return fmt.Errorf("append the Solana %s posting: %w", hold.Purpose, err)
			}
			consumed := tx.Exec(`
				UPDATE withdrawal_reservations
				   SET status = 'consumed', settlement_posting_id = ?,
				       terminal_at = ?, updated_at = ?
				 WHERE id = ? AND status = 'active'
			`, postingID, now, now, hold.ID)
			if consumed.Error != nil {
				return fmt.Errorf("consume the Solana %s hold: %w", hold.Purpose, consumed.Error)
			}
			if consumed.RowsAffected != 1 {
				return ErrStateConflict
			}
		}

		confirmed := tx.Exec(`
			UPDATE withdrawals
			   SET status = 'confirmed', completed_at = ?, updated_at = ?
			 WHERE id = ? AND status = 'confirming'
		`, now, now, candidate.WithdrawalID)
		if confirmed.Error != nil {
			return fmt.Errorf("confirm the Solana withdrawal: %w", confirmed.Error)
		}
		if confirmed.RowsAffected != 1 {
			return ErrStateConflict
		}
		return nil
	})
}
