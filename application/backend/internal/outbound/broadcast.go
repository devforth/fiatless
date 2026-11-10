package outbound

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// BroadcastPolicy follows from the chain's single-send property; it is not a preference.
type BroadcastPolicy int

// Bounds the outcome record once the cycle's own context is gone.
const recordTimeout = 5 * time.Second

// A write that must land after a stop or a deadline cut the cycle, as an outcome record or a claim's release does.
func RecordContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), recordTimeout)
}

const (
	// No nonce: a retry is a second includable tx, so only the chain's absence proof frees the row (Solana, Tron).
	HoldInSigning BroadcastPolicy = iota
	// A rejected send consumed no sequence, so it requeues; an unanswered one parks in `broadcast` (XRPL).
	RequeueRejectedParkAmbiguous
)

// Sends outside the transaction so a hanging node holds no row locks.
// A transport failure is ambiguous; only the node's own refusal is a rejection.
func (s *Store) Broadcast(
	ctx context.Context, prepared Prepared, policy BroadcastPolicy, retryDelay time.Duration,
	send func(context.Context, []byte) (SendOutcome, string, error),
) (SendOutcome, error) {
	if s == nil || s.db == nil || ctx == nil || send == nil ||
		prepared.BroadcastAttemptID == uuid.Nil || retryDelay < 0 {
		return "", ErrInvalidStore
	}
	outcome, reference, sendErr := send(ctx, prepared.Wire())
	if sendErr != nil && outcome != SendRejected {
		outcome = SendAmbiguous
	}
	switch outcome {
	case SendAccepted, SendRejected, SendAmbiguous:
	default:
		outcome = SendAmbiguous
	}

	// Detached: a stop or a deadline that cut the send must not leave the attempt open.
	recordCtx, cancel := RecordContext(ctx)
	defer cancel()
	err := s.transaction(recordCtx, func(tx *gorm.DB) error {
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
			return fmt.Errorf("record %s broadcast outcome: %w", s.lane.Name, result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrStateConflict
		}
		switch {
		case outcome == SendAccepted:
			return s.MarkBroadcast(tx, prepared.WithdrawalID, prepared.WithdrawalFencingToken, prepared.TxHash)
		case policy == HoldInSigning:
			return nil
		case policy == RequeueRejectedParkAmbiguous && outcome == SendAmbiguous:
			// An unanswered send may still land, so the row must say `broadcast`.
			return s.MarkBroadcast(tx, prepared.WithdrawalID, prepared.WithdrawalFencingToken, prepared.TxHash)
		default:
			return s.requeue(tx, prepared, retryDelay, safeCode)
		}
	})
	if err != nil {
		return "", err
	}
	return outcome, nil
}

// MarkBroadcast leaves `signing`, so no second signing can be claimed.
func (s *Store) MarkBroadcast(tx *gorm.DB, withdrawalID uuid.UUID, fence int64, txHash string) error {
	moved := tx.Exec(`
		UPDATE withdrawals
		   SET status = 'broadcast', tx_hash = ?, broadcast_at = clock_timestamp(),
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'signing' AND lease_fencing_token = ?
	`, txHash, withdrawalID, fence)
	if moved.Error != nil {
		return fmt.Errorf("mark %s withdrawal broadcast: %w", s.lane.Name, moved.Error)
	}
	if moved.RowsAffected != 1 {
		return ErrStateConflict
	}
	return nil
}

// The send's code replaces whatever kept the row queued before: a held-back code must not outlive its claim.
func (s *Store) requeue(tx *gorm.DB, prepared Prepared, retryDelay time.Duration, code string) error {
	requeued := tx.Exec(`
		UPDATE withdrawals
		   SET status = 'queued',
		       next_attempt_at = clock_timestamp() + make_interval(secs => ? / 1000000.0),
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       last_error = ?, last_error_at = clock_timestamp(),
		       updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'signing' AND lease_fencing_token = ?
	`, retryDelay.Microseconds(), code, prepared.WithdrawalID, prepared.WithdrawalFencingToken)
	if requeued.Error != nil {
		return fmt.Errorf("requeue the %s withdrawal: %w", s.lane.Name, requeued.Error)
	}
	if requeued.RowsAffected != 1 {
		return ErrStateConflict
	}
	return nil
}
