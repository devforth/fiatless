package bitcoinoutbound

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

var ErrStateConflict = errors.New("Bitcoin outbound state changed underneath the worker")

// Broadcast sends the exact signed bytes and records what the node said.
//
// # Why the send happens outside the transaction
//
// A network call inside an open transaction holds its row locks for the duration
// of the call. On a slow or hanging node that starves every other worker on the
// same rows, and the timeout that eventually fires is longer than the lease. The
// send therefore happens first, and only its OUTCOME is written under a lock.
func (s *Store) Broadcast(
	ctx context.Context,
	prepared PreparedTransaction,
	retryDelay time.Duration,
	send func(context.Context, []byte) (SendOutcome, string, error),
) (SendOutcome, error) {
	if s == nil || s.db == nil || ctx == nil || send == nil ||
		prepared.BroadcastAttemptID == uuid.Nil {
		return "", ErrInvalidStore
	}
	if retryDelay < 0 {
		return "", fmt.Errorf("%w: negative retry delay", ErrInvalidStore)
	}

	outcome, providerReference, sendErr := send(ctx, prepared.SignedTransactionBytes())
	if sendErr != nil && outcome != SendRejected {
		// A transport failure never reached a decision. Only the node's own
		// stated refusal is a rejection.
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
			   SET status = ?,
			       provider_reference = NULLIF(?, ''),
			       safe_error_code = NULLIF(?, ''),
			       completed_at = clock_timestamp(),
			       updated_at = clock_timestamp()
			 WHERE id = ? AND attempt_token = ? AND status = 'started'
		`, string(outcome), providerReference, safeCode,
			prepared.BroadcastAttemptID, prepared.BroadcastAttemptToken)
		if result.Error != nil {
			return fmt.Errorf("record Bitcoin broadcast outcome: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrStateConflict
		}

		if outcome == SendAccepted {
			// An accepted send moves the withdrawal out of signing so no second
			// signing can be claimed for it.
			moved := tx.Exec(`
				UPDATE withdrawals
				   SET status = 'broadcast', tx_hash = ?, broadcast_at = clock_timestamp(),
				       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
				       updated_at = clock_timestamp()
				 WHERE id = ? AND status = 'signing' AND lease_fencing_token = ?
			`, prepared.TxID, prepared.WithdrawalID, prepared.WithdrawalFencingToken)
			if moved.Error != nil {
				return fmt.Errorf("mark Bitcoin withdrawal broadcast: %w", moved.Error)
			}
			if moved.RowsAffected != 1 {
				return ErrStateConflict
			}
			return nil
		}

		// BITCOIN NEEDS NO EXPIRY SWEEP, and this is why.
		//
		// On Tron a failed send leaves the withdrawal in `signing` until its
		// expiration proves the transaction dead; on EVM a reconciliation lane
		// reconstructs the answer from nonce state. Bitcoin needs neither,
		// because retrying is safe UNCONDITIONALLY: the next attempt spends the
		// SAME outpoints, and the chain guarantees that at most one transaction
		// spending them can ever confirm. So even a send whose outcome is
		// unknown — which might be propagating right now — can be re-signed and
		// re-sent without any risk of paying twice.
		//
		// The coins stay reserved. They must: migration 42 refuses to release a
		// signed reservation, and it is exactly that shared coin set which makes
		// the retry safe rather than a second payment.
		requeued := tx.Exec(`
			UPDATE withdrawals
			   SET status = 'queued',
			       next_attempt_at = clock_timestamp() + make_interval(secs => ? / 1000000.0),
			       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
			       updated_at = clock_timestamp()
			 WHERE id = ? AND status = 'signing' AND lease_fencing_token = ?
		`, retryDelay.Microseconds(), prepared.WithdrawalID, prepared.WithdrawalFencingToken)
		if requeued.Error != nil {
			return fmt.Errorf("requeue the Bitcoin withdrawal: %w", requeued.Error)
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
// never produced a transaction.
//
// # Why this has to exist even though Bitcoin needs no recovery lane
//
// The lane's design note — a rejected or unknown send can simply requeue, so
// there is no expiry sweep — is about BROADCAST outcomes. It does not cover the
// signing step, and Claim moves a withdrawal to `signing` in its own transaction
// before PrepareSignedTransaction runs. Since Claim only ever matches `queued`,
// anything that fails in between leaves the withdrawal in `signing` where no
// worker can ever claim it again: a fee estimate outside policy, a treasury that
// cannot cover the payment, more coins needed than one transaction may hold.
// Those are the ORDINARY failures, and every one of them was terminal.
//
// Nothing durable is being undone here. PrepareSignedTransaction is a single
// transaction, so a failure inside it has already rolled back its reservation and
// its intent; what survives is only the claim itself.
// safeErrorCode is a CODE, not a message. The column is named
// last_safe_error_code because its contents are safe to surface, and a raw Go
// error string is not: it can carry an address, an amount, or a node's reply.
type safeErrorCode string

const (
	CodeSigningFailed          safeErrorCode = "signing_failed"
	CodeFeeEstimateUnavailable safeErrorCode = "fee_estimate_unavailable"
	CodeInsufficientFunds      safeErrorCode = "insufficient_funds"
)

func (s *Store) ReleaseClaim(
	ctx context.Context, lease Lease, retryDelay time.Duration, code safeErrorCode,
) error {
	if s == nil || s.db == nil || ctx == nil || lease.WithdrawalID == uuid.Nil {
		return ErrInvalidStore
	}
	if retryDelay < 0 {
		return fmt.Errorf("%w: negative retry delay", ErrInvalidStore)
	}
	if strings.TrimSpace(string(code)) == "" {
		return fmt.Errorf("%w: a safe error code is required", ErrInvalidStore)
	}
	// last_error carries the CODE, never a raw error string: the column is
	// surfaced, and a Go error can carry an address, an amount or a node reply.
	result := s.db.WithContext(ctx).Exec(`
		UPDATE withdrawals
		   SET status = 'queued',
		       next_attempt_at = clock_timestamp() + make_interval(secs => ? / 1000000.0),
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       last_error = ?, last_error_at = clock_timestamp(),
		       updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'signing' AND lease_fencing_token = ?
	`, retryDelay.Microseconds(), string(code), lease.WithdrawalID, lease.FencingToken)
	if result.Error != nil {
		return fmt.Errorf("release the Bitcoin withdrawal claim: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		// Another worker already moved it, or the lease was superseded. Either
		// way this worker has nothing left to release.
		return ErrStateConflict
	}
	return nil
}
