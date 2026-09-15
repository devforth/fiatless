package outbound

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// BroadcastPolicy is what a send that was not cleanly accepted does to the
// withdrawal; it is the chain's single-send property, not a preference.
type BroadcastPolicy int

const (
	// HoldInSigning leaves a rejected or unanswered send in `signing`: with no
	// nonce a retry is a second includable transaction, so only the chain's
	// own proof that the first cannot land may free the row (Solana, Tron).
	HoldInSigning BroadcastPolicy = iota
	// RequeueRejectedParkAmbiguous requeues a rejected send, whose sequence
	// was not consumed, and parks an unanswered one in `broadcast` for
	// settlement or recovery to resolve (XRPL).
	RequeueRejectedParkAmbiguous
	// RequeueUnlessAccepted requeues every send not cleanly accepted: the
	// retry spends the same outpoints, so the chain admits at most one (Bitcoin).
	RequeueUnlessAccepted
)

// Broadcast sends the exact persisted bytes and records what the node said
// against the started attempt. The send happens outside the transaction so a
// hanging node does not hold row locks. A transport failure is ambiguous;
// only the node's own refusal is a rejection.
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

	err := s.transaction(ctx, func(tx *gorm.DB) error {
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
			// The withdrawal's state must say a signed transaction may still be included.
			return s.MarkBroadcast(tx, prepared.WithdrawalID, prepared.WithdrawalFencingToken, prepared.TxHash)
		default:
			return s.requeue(tx, prepared, retryDelay)
		}
	})
	if err != nil {
		return "", err
	}
	return outcome, nil
}

// MarkBroadcast moves the withdrawal out of signing so no second signing can
// be claimed for it, carrying the hash settlement will look for. It is the
// accepted send's write, and the same write a family performs when it adopts a
// signed transaction found on chain after its send outcome was never learned.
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

func (s *Store) requeue(tx *gorm.DB, prepared Prepared, retryDelay time.Duration) error {
	requeued := tx.Exec(`
		UPDATE withdrawals
		   SET status = 'queued',
		       next_attempt_at = clock_timestamp() + make_interval(secs => ? / 1000000.0),
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'signing' AND lease_fencing_token = ?
	`, retryDelay.Microseconds(), prepared.WithdrawalID, prepared.WithdrawalFencingToken)
	if requeued.Error != nil {
		return fmt.Errorf("requeue the %s withdrawal: %w", s.lane.Name, requeued.Error)
	}
	if requeued.RowsAffected != 1 {
		return ErrStateConflict
	}
	return nil
}
