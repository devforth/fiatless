package outbound

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// BroadcastPolicy is what a send that was not cleanly accepted does to the
// withdrawal, and it is the chain's single-send property, not a preference.
type BroadcastPolicy int

const (
	// HoldInSigning leaves a rejected or unanswered send in `signing`. With no
	// nonce, a retry takes a fresh blockhash or reference block and is a
	// second, independently includable transaction; only the chain's own
	// proof that the first can no longer land may free the row (Solana, Tron).
	HoldInSigning BroadcastPolicy = iota
	// RequeueRejectedParkAmbiguous requeues a rejected send — the node said
	// the transaction can never apply as written and nothing consumed the
	// sequence, so the retry reuses it and the chain picks at most one — and
	// PARKS an unanswered one in `broadcast`, where settlement finds it if it
	// landed and recovery frees it once the window is provably closed (XRPL).
	RequeueRejectedParkAmbiguous
	// RequeueUnlessAccepted requeues every send that was not cleanly accepted:
	// the retry spends the same outpoints, so the chain admits at most one of
	// the two whatever a lost reply was hiding (Bitcoin).
	RequeueUnlessAccepted
)

// Broadcast sends the exact persisted bytes and records what the node said
// against the started attempt.
//
// The send happens OUTSIDE the transaction: a network call inside an open
// transaction holds its row locks for the duration, and on a hanging node
// that starves every worker on the same rows. Only the outcome is written
// under a lock. A transport failure never reached a decision — the bytes may
// be propagating right now — so it is ambiguous; only the node's own stated
// refusal is a rejection.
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
			return s.markBroadcast(tx, prepared)
		case policy == HoldInSigning:
			return nil
		case policy == RequeueRejectedParkAmbiguous && outcome == SendAmbiguous:
			// What the node answered is on the attempt; the withdrawal's own
			// state must describe what could still happen to the money, which
			// is "a signed transaction may be included".
			return s.markBroadcast(tx, prepared)
		default:
			return s.requeue(tx, prepared, retryDelay)
		}
	})
	if err != nil {
		return "", err
	}
	return outcome, nil
}

// markBroadcast moves the withdrawal out of signing so no second signing can
// be claimed for it, carrying the hash settlement will look for.
func (s *Store) markBroadcast(tx *gorm.DB, prepared Prepared) error {
	moved := tx.Exec(`
		UPDATE withdrawals
		   SET status = 'broadcast', tx_hash = ?, broadcast_at = clock_timestamp(),
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'signing' AND lease_fencing_token = ?
	`, prepared.TxHash, prepared.WithdrawalID, prepared.WithdrawalFencingToken)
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
