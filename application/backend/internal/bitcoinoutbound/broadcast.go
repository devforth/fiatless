package bitcoinoutbound

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"fiatless/internal/outbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

var ErrStateConflict = outbound.ErrStateConflict

// A refunded send or dry run waits about a block: the fee floor moves with blocks.
const resendBackoff = 10 * time.Minute

// Rejected or unknown requeues: the retry spends the same outpoints, so at most one tx can confirm.
// Sends outside the transaction so a hanging node holds no row locks.
func (s *Store) Broadcast(
	ctx context.Context,
	prepared PreparedTransaction,
	retryDelay time.Duration,
	send func(context.Context, []byte) (SendOutcome, string, error),
) (SendOutcome, error) {
	if s == nil || s.db == nil || s.lane == nil || ctx == nil || send == nil ||
		prepared.BroadcastAttemptID == uuid.Nil || retryDelay < 0 {
		return "", ErrInvalidStore
	}
	outcome, reference, sendErr := send(ctx, prepared.Wire())
	if sendErr != nil && outcome != SendRejected {
		// A transport failure never reached a decision; only a stated refusal rejects.
		outcome = SendAmbiguous
	}
	code := ""
	switch outcome {
	case SendAccepted:
		if strings.TrimSpace(reference) == "" {
			// "Already in the UTXO set" echoes no txid, and ck_outbound_broadcast_attempt_result requires one.
			reference = prepared.TxID
		}
	case SendRejected:
		code = refusalCode(sendErr)
	default:
		outcome, code = SendAmbiguous, codeSendOutcomeUnknown
	}
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		recorded := tx.Exec(`
			UPDATE outbound_broadcast_attempts
			   SET status = ?, provider_reference = NULLIF(?, ''), safe_error_code = NULLIF(?, ''),
			       completed_at = clock_timestamp(), updated_at = clock_timestamp()
			 WHERE id = ? AND attempt_token = ? AND status = 'started'
		`, string(outcome), reference, code, prepared.BroadcastAttemptID, prepared.BroadcastAttemptToken)
		if recorded.Error != nil {
			return fmt.Errorf("record the Bitcoin broadcast outcome: %w", recorded.Error)
		}
		if recorded.RowsAffected != 1 {
			return ErrStateConflict
		}
		if outcome == SendAccepted {
			return s.lane.MarkBroadcast(tx, prepared.WithdrawalID, prepared.WithdrawalFencingToken, prepared.TxHash)
		}
		var signedHere bool
		if err := tx.Raw(`
			SELECT EXISTS (SELECT 1 FROM signed_transaction_intents
			                WHERE withdrawal_id = ? AND withdrawal_fencing_token = ?)
		`, prepared.WithdrawalID, prepared.WithdrawalFencingToken).Row().Scan(&signedHere); err != nil {
			return fmt.Errorf("read what this Bitcoin claim signed: %w", err)
		}
		// Back-pressure spends no attempt: the node's floor or start, whichever version, or no answer to a re-send.
		refund, delay := 0, retryDelay
		if code == codeFeeBelowNodeFloor || code == sweepNodeNotReady || (code == codeSendOutcomeUnknown && !signedHere) {
			refund, delay = 1, resendBackoff
		}
		requeued := tx.Exec(`
			UPDATE withdrawals
			   SET status = 'queued',
			       next_attempt_at = clock_timestamp() + make_interval(secs => ? / 1000000.0),
			       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
			       attempt_count = attempt_count - ?,
			       last_error = ?, last_error_at = clock_timestamp(), updated_at = clock_timestamp()
			 WHERE id = ? AND status = 'signing' AND lease_fencing_token = ?
		`, delay.Microseconds(), refund, code, prepared.WithdrawalID, prepared.WithdrawalFencingToken)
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

// Closed unknown before anything goes out again, so a late refusal never sits over an acceptance: each send has one
// sender, and the next claim re-sends under an attempt of its own. A send inside its worker's lease is left to it.
func (s *Store) CloseStrandedSends(ctx context.Context, networkIDs []uuid.UUID) (int64, error) {
	if s == nil || s.db == nil || ctx == nil || len(networkIDs) == 0 {
		return 0, ErrInvalidStore
	}
	result := s.db.WithContext(ctx).Exec(`
		UPDATE outbound_broadcast_attempts AS attempt
		   SET status = 'ambiguous', safe_error_code = ?,
		       completed_at = clock_timestamp(), updated_at = clock_timestamp()
		  FROM withdrawals AS withdrawal
		  JOIN chain_runtime_identities AS runtime
		    ON runtime.blockchain_id = withdrawal.blockchain_id
		   AND runtime.namespace = 'bip122'
		   AND runtime.activated_at <= clock_timestamp()
		 WHERE attempt.withdrawal_id = withdrawal.id
		   AND attempt.blockchain_id = withdrawal.blockchain_id
		   AND attempt.status = 'started'
		   AND withdrawal.blockchain_id IN ?
		   AND withdrawal.status = 'signing'
		   AND withdrawal.lease_expires_at <= clock_timestamp()
	`, codeSendOutcomeUnknown, networkIDs)
	if result.Error != nil {
		return 0, fmt.Errorf("close the stranded Bitcoin payout sends: %w", result.Error)
	}
	return result.RowsAffected, nil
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

// A payout below its destination's dust limit; the API refuses one at creation.
const (
	CodeAmountBelowDustLimit = "amount_below_dust_limit"
	amountBelowDustMessage   = "the amount is below the dust limit of the destination's address type, so no node " +
		"would relay it; nothing was signed"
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
