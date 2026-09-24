package bitcoinoutbound

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"time"

	"fiatless/internal/outbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

var ErrStateConflict = outbound.ErrStateConflict

// Rejected or unknown requeues: the retry spends the same outpoints, so at most one tx can confirm.
func (s *Store) Broadcast(
	ctx context.Context,
	prepared PreparedTransaction,
	retryDelay time.Duration,
	send func(context.Context, []byte) (SendOutcome, string, error),
) (SendOutcome, error) {
	if s == nil || s.lane == nil || send == nil {
		return "", ErrInvalidStore
	}
	return s.lane.Broadcast(ctx, prepared.Prepared, outbound.RequeueUnlessAccepted, retryDelay,
		func(ctx context.Context, wire []byte) (SendOutcome, string, error) {
			outcome, providerReference, sendErr := send(ctx, wire)
			if sendErr != nil && outcome != SendRejected {
				// A transport failure never reached a decision; only a stated refusal rejects.
				outcome = SendAmbiguous
			}
			if outcome == SendAccepted && strings.TrimSpace(providerReference) == "" {
				// "Already in the UTXO set" echoes no txid, and ck_outbound_broadcast_attempt_result requires one.
				providerReference = prepared.TxID
			}
			return outcome, providerReference, sendErr
		})
}

// Re-sending the same bytes is safe: a node reports "in mempool" and "already mined" as acceptance.
func (s *Store) RecoverStrandedSend(
	ctx context.Context,
	networkIDs []uuid.UUID,
	retryDelay time.Duration,
	send func(context.Context, []byte) (SendOutcome, string, error),
) (SendOutcome, error) {
	if s == nil || s.db == nil || ctx == nil || send == nil || len(networkIDs) == 0 {
		return "", ErrInvalidStore
	}
	var stranded struct {
		WithdrawalID uuid.UUID `gorm:"column:withdrawal_id"`
		Fence        int64     `gorm:"column:lease_fencing_token"`
		IntentID     uuid.UUID `gorm:"column:signed_transaction_intent_id"`
		AttemptID    uuid.UUID `gorm:"column:attempt_id"`
		AttemptToken uuid.UUID `gorm:"column:attempt_token"`
		TxID         string    `gorm:"column:tx_hash"`
		Wire         []byte    `gorm:"column:signed_transaction_bytes"`
		Digest       []byte    `gorm:"column:signed_transaction_sha256"`
	}
	result := s.db.WithContext(ctx).Raw(`
		SELECT withdrawal.id AS withdrawal_id, withdrawal.lease_fencing_token,
		       intent.id AS signed_transaction_intent_id,
		       attempt.id AS attempt_id, attempt.attempt_token,
		       intent.tx_hash, intent.signed_transaction_bytes,
		       intent.signed_transaction_sha256
		  FROM withdrawals AS withdrawal
		  JOIN chain_runtime_identities AS runtime
		    ON runtime.blockchain_id = withdrawal.blockchain_id
		   AND runtime.namespace = 'bip122'
		   AND runtime.activated_at <= clock_timestamp()
		  JOIN outbound_broadcast_attempts AS attempt
		    ON attempt.withdrawal_id = withdrawal.id
		   AND attempt.blockchain_id = withdrawal.blockchain_id
		   AND attempt.withdrawal_fencing_token = withdrawal.lease_fencing_token
		   AND attempt.status = 'started'
		  JOIN signed_transaction_intents AS intent
		    ON intent.id = attempt.signed_transaction_intent_id
		 WHERE withdrawal.blockchain_id IN ?
		   AND withdrawal.status = 'signing'
		   AND withdrawal.lease_expires_at <= clock_timestamp()
		 ORDER BY withdrawal.lease_expires_at, withdrawal.id
		 LIMIT 1
	`, networkIDs).Scan(&stranded)
	if result.Error != nil {
		return "", fmt.Errorf("load a stranded Bitcoin send: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return "", ErrNoWork
	}
	// The only path that reads the bytes back, so the digest is checked here.
	if digest := sha256.Sum256(stranded.Wire); !bytes.Equal(digest[:], stranded.Digest) {
		return "", fmt.Errorf(
			"%w: stored Bitcoin transaction %s does not match its recorded digest",
			ErrStateConflict, stranded.IntentID)
	}
	return s.Broadcast(ctx, PreparedTransaction{
		Prepared: outbound.PreparedFrom(
			stranded.WithdrawalID, stranded.Fence, stranded.IntentID,
			stranded.AttemptID, stranded.AttemptToken, stranded.TxID, stranded.Wire),
		TxID: stranded.TxID,
	}, retryDelay, send)
}

var ErrNothingLanded = errors.New("no Bitcoin withdrawal has a landed transaction to adopt")

type AdoptedTransaction struct {
	WithdrawalID uuid.UUID
	TxID         string
}

// The only route for a requeued send whose original confirmed: settlement claims `broadcast`/`confirming` only.
// A live signing episode is left alone: its worker may be inside Broadcast.
func (s *Store) AdoptLandedTransaction(
	ctx context.Context, networkIDs []uuid.UUID,
) (AdoptedTransaction, error) {
	if s == nil || s.db == nil || ctx == nil || len(networkIDs) == 0 {
		return AdoptedTransaction{}, ErrInvalidStore
	}
	var adopted AdoptedTransaction
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var row struct {
			WithdrawalID uuid.UUID `gorm:"column:withdrawal_id"`
			Status       string    `gorm:"column:status"`
			IntentID     uuid.UUID `gorm:"column:intent_id"`
			TxID         string    `gorm:"column:txid"`
		}
		result := tx.Raw(`
			SELECT withdrawal.id AS withdrawal_id, withdrawal.status,
			       intent.signed_transaction_intent_id AS intent_id, intent.txid
			  FROM withdrawals AS withdrawal
			  JOIN chain_runtime_identities AS runtime
			    ON runtime.blockchain_id = withdrawal.blockchain_id
			   AND runtime.namespace = 'bip122'
			   AND runtime.activated_at <= clock_timestamp()
			  JOIN bitcoin_transaction_intents AS intent
			    ON intent.withdrawal_id = withdrawal.id
			   AND intent.blockchain_id = withdrawal.blockchain_id
			  -- The deployment's OWN ingested chain, not a node's assertion. A
			  -- detected transaction is enough: waiting for confirmation would
			  -- leave the row claimable for a re-signing in the meantime.
			  JOIN chain_transactions AS landed
			    ON landed.blockchain_id = intent.blockchain_id
			   AND landed.tx_hash = intent.txid
			   AND landed.state <> 'reverted'
			 WHERE withdrawal.blockchain_id IN ?
			   AND withdrawal.status IN ('queued', 'signing')
			   AND (withdrawal.status = 'queued' OR
			        withdrawal.lease_expires_at <= clock_timestamp())
			 ORDER BY withdrawal.created_at, intent.txid
			 LIMIT 1
			   FOR UPDATE OF withdrawal SKIP LOCKED
		`, networkIDs).Scan(&row)
		if result.Error != nil {
			return fmt.Errorf("load a landed Bitcoin transaction: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrNothingLanded
		}

		// ck_withdrawals_queue and ck_withdrawals_lease require next_attempt_at and the lease cleared.
		moved := tx.Exec(`
			UPDATE withdrawals
			   SET status = 'broadcast', tx_hash = ?, broadcast_at = clock_timestamp(),
			       next_attempt_at = NULL,
			       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
			       updated_at = clock_timestamp()
			 WHERE id = ? AND status = ?
		`, row.TxID, row.WithdrawalID, row.Status)
		if moved.Error != nil {
			return fmt.Errorf("adopt the landed Bitcoin transaction: %w", moved.Error)
		}
		if moved.RowsAffected != 1 {
			return ErrStateConflict
		}

		// Close the open attempt, or it stays in the stranded-send index forever.
		closed := tx.Exec(`
			UPDATE outbound_broadcast_attempts
			   SET status = 'accepted', provider_reference = ?,
			       completed_at = clock_timestamp(), updated_at = clock_timestamp()
			 WHERE signed_transaction_intent_id = ? AND status = 'started'
		`, row.TxID, row.IntentID)
		if closed.Error != nil {
			return fmt.Errorf("close the adopted Bitcoin send attempt: %w", closed.Error)
		}

		adopted = AdoptedTransaction{WithdrawalID: row.WithdrawalID, TxID: row.TxID}
		return nil
	})
	if err != nil {
		return AdoptedTransaction{}, err
	}
	return adopted, nil
}

// A code, never a message: last_safe_error_code is surfaced, and raw errors can carry addresses or amounts.
type safeErrorCode string

const (
	CodeSigningFailed = safeErrorCode("signing_failed")
	// The payout waits for the treasury's coins; the gate and a claim that raced it both name it so.
	CodeTreasuryFundsInsufficient = safeErrorCode("treasury_funds_insufficient")
	CodeAccountFrozen             = safeErrorCode(outbound.AccountFrozenCode)
)

// Claim matches only `queued`, so a signing that produced nothing must release or the row strands.
func (s *Store) ReleaseClaim(
	ctx context.Context, lease Lease, retryDelay time.Duration, code safeErrorCode,
) error {
	if s == nil || s.lane == nil {
		return ErrInvalidStore
	}
	return s.lane.ReleaseClaim(ctx, lease, retryDelay, string(code))
}
