package tronoutbound

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// SendOutcome is what a node replied to one broadcast of the exact persisted
// bytes. Ambiguous is not a failure: it means the outcome is unknown, and on
// Tron an unknown outcome becomes knowable once the transaction's expiration
// passes.
type SendOutcome string

const (
	SendAccepted  SendOutcome = "accepted"
	SendRejected  SendOutcome = "rejected"
	SendAmbiguous SendOutcome = "ambiguous"
)

// Broadcast sends the exact persisted bytes and records the outcome against the
// started attempt. The bytes are never re-derived: re-signing would produce a
// different transaction that could be included alongside this one.
//
// A send whose transport fails after the request left this process is recorded
// ambiguous rather than rejected. Calling it rejected would be a claim this
// code cannot support, and acting on it would risk a second transfer.
func (s *Store) Broadcast(
	ctx context.Context,
	prepared PreparedTransaction,
	send func(context.Context, []byte) (SendOutcome, string, error),
) (SendOutcome, error) {
	if s == nil || s.db == nil || ctx == nil || send == nil ||
		prepared.BroadcastAttemptID == uuid.Nil {
		return "", ErrInvalidStore
	}

	outcome, providerReference, sendErr := send(ctx, prepared.SignedTransactionBytes())
	if sendErr != nil {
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
			return fmt.Errorf("record Tron broadcast outcome: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrStateConflict
		}
		if outcome != SendAccepted {
			return nil
		}
		// An accepted send moves the withdrawal out of signing so no second
		// signing can be claimed for it.
		moved := tx.Exec(`
			UPDATE withdrawals
			   SET status = 'broadcast', tx_hash = ?, broadcast_at = clock_timestamp(),
			       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
			       updated_at = clock_timestamp()
			 WHERE id = ? AND status = 'signing' AND lease_fencing_token = ?
		`, prepared.TxHash, prepared.WithdrawalID, prepared.WithdrawalFencingToken)
		if moved.Error != nil {
			return fmt.Errorf("mark Tron withdrawal broadcast: %w", moved.Error)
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

// AdoptedTransaction is one signed Tron transaction found on chain after its
// send outcome was never learned.
type AdoptedTransaction struct {
	WithdrawalID              uuid.UUID
	SignedTransactionIntentID uuid.UUID
	TxHash                    string
}

// AdoptLandedTransaction moves a withdrawal whose send outcome was never learned
// onto the settlement path, keyed on the exact hash that was signed.
//
// Broadcast leaves signing only on a clean acceptance. When the node's reply was
// ambiguous the bytes may still have propagated, and if they did, nothing else
// would ever notice: settlement considers only broadcast and confirming, and the
// expiry proof below refuses to requeue a transaction that reached the chain. The
// withdrawal would sit in signing with both holds active — money the project
// cannot spend and a customer cannot receive — until a human moved it.
//
// The hash appearing in chain_transactions is the same evidence an acceptance
// would have been, arriving late, so it produces the same write. It is not
// evidence that any transaction landed but that THIS one did: an adoption keyed
// on anything looser than the immutable intent hash would attach the withdrawal
// to a transfer it did not make.
//
// Only the live signing episode is adopted. Its holds are the active ones and its
// intent is the one settlement picks, so binding the two to the same fence is
// what keeps the adopted hash and the settled hash from being different rows.
//
// A reverted transaction is not adopted. Migration 32 treats it as never having
// reached the chain — it is what lets a re-signing be admitted — and adopting one
// would park the withdrawal in broadcast, where no loop looks.
func (s *Store) AdoptLandedTransaction(
	ctx context.Context,
	networkIDs []uuid.UUID,
) (AdoptedTransaction, error) {
	if s == nil || s.db == nil || ctx == nil || len(networkIDs) == 0 {
		return AdoptedTransaction{}, ErrInvalidStore
	}

	var adopted AdoptedTransaction
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var row struct {
			WithdrawalID uuid.UUID `gorm:"column:withdrawal_id"`
			IntentID     uuid.UUID `gorm:"column:intent_id"`
			TxHash       string    `gorm:"column:tx_hash"`
			Fence        int64     `gorm:"column:lease_fencing_token"`
		}
		result := tx.Raw(`
			SELECT tron_intent.withdrawal_id,
			       tron_intent.signed_transaction_intent_id AS intent_id,
			       intent.tx_hash,
			       withdrawal.lease_fencing_token
			  FROM tron_transaction_intents AS tron_intent
			  JOIN signed_transaction_intents AS intent
			    ON intent.id = tron_intent.signed_transaction_intent_id
			  JOIN withdrawals AS withdrawal
			    ON withdrawal.id = tron_intent.withdrawal_id
			 WHERE withdrawal.status = 'signing'
			   AND withdrawal.blockchain_id IN ?
			   AND intent.withdrawal_fencing_token = withdrawal.lease_fencing_token
			   AND NOT EXISTS (
			       SELECT 1
			         FROM outbound_broadcast_attempts AS attempt
			        WHERE attempt.signed_transaction_intent_id = intent.id
			          AND attempt.status = 'started'
			          -- An attempt is only in flight while a worker is still
			          -- there to finish it. A process that died between
			          -- PrepareSignedTransaction and Broadcast leaves this row
			          -- open forever, and nothing else ever closes it — so
			          -- without the lease check both endings were blocked and
			          -- the withdrawal was stranded by a corpse.
			          AND withdrawal.lease_expires_at > clock_timestamp()
			   )
			   AND EXISTS (
			       SELECT 1
			         FROM chain_transactions AS landed
			        WHERE landed.blockchain_id = intent.blockchain_id
			          AND landed.tx_hash = intent.tx_hash
			          AND landed.state <> 'reverted'
			   )
			 ORDER BY tron_intent.expiration
			 LIMIT 1
			 FOR UPDATE OF withdrawal
		`, networkIDs).Scan(&row)
		if result.Error != nil {
			return fmt.Errorf("load landed Tron transaction: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrNothingLanded
		}

		// The same write an accepted send performs, for the same reason: nothing
		// may re-sign a withdrawal whose transaction is already on chain.
		moved := tx.Exec(`
			UPDATE withdrawals
			   SET status = 'broadcast', tx_hash = ?, broadcast_at = clock_timestamp(),
			       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
			       updated_at = clock_timestamp()
			 WHERE id = ? AND status = 'signing' AND lease_fencing_token = ?
		`, row.TxHash, row.WithdrawalID, row.Fence)
		if moved.Error != nil {
			return fmt.Errorf("adopt landed Tron transaction: %w", moved.Error)
		}
		if moved.RowsAffected != 1 {
			return ErrStateConflict
		}

		adopted = AdoptedTransaction{
			WithdrawalID: row.WithdrawalID, SignedTransactionIntentID: row.IntentID,
			TxHash: row.TxHash,
		}
		return nil
	})
	if err != nil {
		return AdoptedTransaction{}, err
	}
	return adopted, nil
}

// DeadTransaction is one signed Tron transaction proven unable to reach the
// chain.
type DeadTransaction struct {
	WithdrawalID              uuid.UUID
	SignedTransactionIntentID uuid.UUID
	TxHash                    string
	Expiration                time.Time
}

// ResolveExpiredTransaction converts an unknown send outcome into a proven
// non-send, which is the one thing Tron makes easier than EVM.
//
// EVM has to reconstruct whether a transaction landed by reading account nonce
// state and reconciling node disagreement. Tron bakes an expiration into the
// signed bytes: once it passes, no node will ever include that transaction. So
// if the window has closed and no chain transaction carries its hash, the
// transfer definitively did not happen, the holds can be released, and the
// withdrawal can be signed again.
//
// Both conditions are required. Expiry alone is not enough — a transaction can
// be included right up to its expiration, and the ledger may simply not have
// scanned it yet — which is why this also requires the canonical absence and
// why the caller must not run it ahead of the scanner.
func (s *Store) ResolveExpiredTransaction(
	ctx context.Context,
	lease Lease,
	retryDelay time.Duration,
) (DeadTransaction, error) {
	return s.resolveDead(ctx, &lease, nil, retryDelay)
}

// RecoverNext resolves one withdrawal anywhere on these networks whose signed
// transaction can no longer be included, without needing to hold its lease.
//
// It does not take the lease over, because the durable state will not allow it:
// while a withdrawal is in signing, its lease owner, acquisition time and fence
// are immutable. That rule is what makes a signed transaction belong to exactly
// one signing episode, so recovery works differently — it proves the transaction
// is dead and moves the withdrawal out of signing in a single transaction, under
// the lease that is already there.
//
// Exclusivity comes from that transaction, not from ownership. Two recovery
// replicas racing the same withdrawal serialize on the row lock, and the loser
// finds nothing left in signing to resolve.
func (s *Store) RecoverNext(
	ctx context.Context,
	owner string,
	networkIDs []uuid.UUID,
	retryDelay time.Duration,
) (DeadTransaction, error) {
	if owner == "" || len(networkIDs) == 0 {
		return DeadTransaction{}, ErrInvalidStore
	}
	return s.resolveDead(ctx, nil, &recoveryScope{owner: owner, networkIDs: networkIDs}, retryDelay)
}

// recoveryScope selects a candidate by network instead of by lease. owner names
// who performed the release; it is recorded, not authorised against.
type recoveryScope struct {
	owner      string
	networkIDs []uuid.UUID
}

// resolveDead is the single implementation of the proof and the money it
// releases. Either the caller holds the lease and names the withdrawal, or the
// recovery loop scans a set of networks — the evidence required is identical.
func (s *Store) resolveDead(
	ctx context.Context,
	lease *Lease,
	scope *recoveryScope,
	retryDelay time.Duration,
) (DeadTransaction, error) {
	if s == nil || s.db == nil || ctx == nil || retryDelay < 0 ||
		(lease == nil) == (scope == nil) {
		return DeadTransaction{}, ErrInvalidStore
	}

	// The two selectors differ only in how the candidate is chosen. Everything
	// after — expiry passed, nothing in flight, nothing on chain — is the proof,
	// and it is the same either way.
	var (
		selector  string
		arguments []any
		actor     string
	)
	if scope != nil {
		selector = `
		   AND withdrawal.blockchain_id IN ?`
		arguments = []any{scope.networkIDs}
		actor = scope.owner
	} else {
		selector = `
		   AND withdrawal.id = ?
		   AND withdrawal.lease_owner = ?
		   AND withdrawal.lease_fencing_token = ?`
		arguments = []any{lease.WithdrawalID, lease.Owner, lease.FencingToken}
		actor = lease.Owner
	}

	var dead DeadTransaction
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var row struct {
			WithdrawalID uuid.UUID `gorm:"column:withdrawal_id"`
			IntentID     uuid.UUID `gorm:"column:intent_id"`
			TxHash       string    `gorm:"column:tx_hash"`
			Expiration   time.Time `gorm:"column:expiration"`
			Fence        int64     `gorm:"column:lease_fencing_token"`
		}
		// One statement carries the whole proof: the withdrawal is still in
		// signing, the window has closed, nothing is in flight, and no chain
		// transaction carries this hash.
		result := tx.Raw(`
			SELECT tron_intent.withdrawal_id,
			       tron_intent.signed_transaction_intent_id AS intent_id,
			       intent.tx_hash,
			       tron_intent.expiration,
			       withdrawal.lease_fencing_token
			  FROM tron_transaction_intents AS tron_intent
			  JOIN signed_transaction_intents AS intent
			    ON intent.id = tron_intent.signed_transaction_intent_id
			  JOIN withdrawals AS withdrawal
			    ON withdrawal.id = tron_intent.withdrawal_id
			 WHERE withdrawal.status = 'signing'`+selector+`
			   AND tron_intent.expiration <= clock_timestamp()
			   AND NOT EXISTS (
			       SELECT 1
			         FROM outbound_broadcast_attempts AS attempt
			        WHERE attempt.signed_transaction_intent_id = intent.id
			          AND attempt.status = 'started'
			          -- An attempt is only in flight while a worker is still
			          -- there to finish it. A process that died between
			          -- PrepareSignedTransaction and Broadcast leaves this row
			          -- open forever, and nothing else ever closes it — so
			          -- without the lease check both endings were blocked and
			          -- the withdrawal was stranded by a corpse.
			          AND withdrawal.lease_expires_at > clock_timestamp()
			   )
			   AND NOT EXISTS (
			       SELECT 1
			         FROM chain_transactions AS landed
			        WHERE landed.blockchain_id = intent.blockchain_id
			          AND landed.tx_hash = intent.tx_hash
			          -- A reverted transaction is not on the chain. Counting it
			          -- as present stranded the withdrawal forever: adoption
			          -- refuses it too, so nothing could move the row again.
			          -- Safe here and only here, because this arm already
			          -- requires the ref-block window to have CLOSED, and an
			          -- expired Tron transaction can never be re-included even
			          -- if the reorg that dropped it reverses. Migration 32's
			          -- insert guard has always agreed; the two now say the
			          -- same thing.
			          AND landed.state <> 'reverted'
			   )
			 ORDER BY tron_intent.expiration DESC
			 LIMIT 1
			 FOR UPDATE OF withdrawal
		`, arguments...).Scan(&row)
		if result.Error != nil {
			return fmt.Errorf("load expired Tron transaction: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrStillLive
		}

		// Releasing the holds is safe only because of the proof above: the
		// money never left, so the reservation should never have consumed it.
		released := tx.Exec(`
			UPDATE withdrawal_reservations
			   SET status = 'released',
			       release_reason_code = 'expired_without_inclusion',
			       released_by = ?, terminal_at = clock_timestamp(),
			       updated_at = clock_timestamp()
			 WHERE withdrawal_id = ? AND status = 'active'
			   AND withdrawal_fencing_token = ?
		`, actor, row.WithdrawalID, row.Fence)
		if released.Error != nil {
			return fmt.Errorf("release expired Tron reservations: %w", released.Error)
		}
		if released.RowsAffected == 0 {
			return ErrStateConflict
		}

		requeued := tx.Exec(`
			UPDATE withdrawals
			   SET status = 'queued',
			       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
			       next_attempt_at = clock_timestamp() + make_interval(secs => ? / 1000000.0),
			       last_error = 'expired_without_inclusion',
			       last_error_at = clock_timestamp(),
			       updated_at = clock_timestamp()
			 WHERE id = ? AND status = 'signing' AND lease_fencing_token = ?
		`, retryDelay.Microseconds(), row.WithdrawalID, row.Fence)
		if requeued.Error != nil {
			return fmt.Errorf("requeue expired Tron withdrawal: %w", requeued.Error)
		}
		if requeued.RowsAffected != 1 {
			return ErrStateConflict
		}

		dead = DeadTransaction{
			WithdrawalID: row.WithdrawalID, SignedTransactionIntentID: row.IntentID,
			TxHash: row.TxHash, Expiration: row.Expiration.UTC(),
		}
		return nil
	})
	if err != nil {
		return DeadTransaction{}, err
	}
	return dead, nil
}
