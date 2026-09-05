package tronoutbound

import (
	"context"
	"fmt"
	"time"

	"fiatless/internal/outbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// SendOutcome is what a node replied to one broadcast. Ambiguous is not a
// failure: on Tron an unknown outcome becomes knowable once the expiration passes.
type SendOutcome = outbound.SendOutcome

const (
	SendAccepted  = outbound.SendAccepted
	SendRejected  = outbound.SendRejected
	SendAmbiguous = outbound.SendAmbiguous
)

// Broadcast sends the exact persisted bytes and records the outcome against
// the started attempt. A transport failure after the request left is recorded
// ambiguous, not rejected; a send that was not accepted leaves the withdrawal
// in `signing`, where only the expiry proof may free it.
func (s *Store) Broadcast(
	ctx context.Context,
	prepared PreparedTransaction,
	send func(context.Context, []byte) (SendOutcome, string, error),
) (SendOutcome, error) {
	if s == nil || s.lane == nil || send == nil {
		return "", ErrInvalidStore
	}
	return s.lane.Broadcast(ctx, prepared.Prepared, outbound.HoldInSigning, 0,
		func(ctx context.Context, wire []byte) (SendOutcome, string, error) {
			outcome, providerReference, err := send(ctx, wire)
			if err != nil {
				outcome = SendAmbiguous
			}
			return outcome, providerReference, err
		})
}

// AdoptedTransaction is one signed Tron transaction found on chain after its
// send outcome was never learned.
type AdoptedTransaction struct {
	WithdrawalID              uuid.UUID
	SignedTransactionIntentID uuid.UUID
	TxHash                    string
}

// AdoptLandedTransaction moves a withdrawal whose send outcome was never
// learned onto the settlement path, keyed on the exact hash that was signed;
// otherwise an ambiguous send that propagated sits in signing with both holds
// active, since settlement reads only broadcast and confirming. Only the live
// signing episode is adopted. A reverted transaction is not: the intent
// insert guard treats it as never having landed, which admits a re-signing.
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

		// The same write an accepted send performs: nothing may re-sign a landed transaction.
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
// non-send. Tron bakes the expiration into the signed bytes, so once it passes
// no node will include the transaction; with no chain transaction carrying its
// hash, the holds can be released and the withdrawal re-signed. Both
// conditions are required, and the caller must not run it ahead of the scanner.
func (s *Store) ResolveExpiredTransaction(
	ctx context.Context,
	lease Lease,
	retryDelay time.Duration,
) (DeadTransaction, error) {
	return s.resolveDead(ctx, &lease, nil, retryDelay)
}

// RecoverNext resolves one withdrawal on these networks whose signed
// transaction can no longer be included, without holding its lease:
// protect_withdrawal_lease_fence pins the lease while in signing, so recovery
// proves the transaction dead and moves the row in one transaction under the
// lease already there. Racing replicas serialize on the row lock.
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

// resolveDead is the single implementation of the proof; only the candidate
// selector differs.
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
			Exhausted    bool      `gorm:"column:exhausted"`
		}
		// Three row kinds qualify. A `signing` row is a rejected or unanswered
		// send. A `broadcast` row is an accepted send the network dropped, which
		// nothing else looks at again. A `queued` row counts only once its
		// attempts are spent, since the generic reaper refuses every withdrawal
		// with a signed intent. The last predicate is the schema's: the
		// lifecycle trigger admits broadcast -> queued only via
		// xrpl_signed_send_is_provably_absent, so a dropped send with attempts
		// left stays parked, holds intact.
		result := tx.Raw(`
			SELECT tron_intent.withdrawal_id,
			       tron_intent.signed_transaction_intent_id AS intent_id,
			       intent.tx_hash,
			       tron_intent.expiration,
			       withdrawal.lease_fencing_token,
			       (withdrawal.attempt_count >= withdrawal.max_attempts) AS exhausted
			  FROM tron_transaction_intents AS tron_intent
			  JOIN signed_transaction_intents AS intent
			    ON intent.id = tron_intent.signed_transaction_intent_id
			  JOIN withdrawals AS withdrawal
			    ON withdrawal.id = tron_intent.withdrawal_id
			 WHERE withdrawal.status IN ('signing', 'broadcast', 'queued')`+selector+`
			   AND (withdrawal.status = 'signing' OR
			        withdrawal.attempt_count >= withdrawal.max_attempts)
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
		dead = DeadTransaction{
			WithdrawalID: row.WithdrawalID, SignedTransactionIntentID: row.IntentID,
			TxHash: row.TxHash, Expiration: row.Expiration.UTC(),
		}
		if row.Exhausted {
			return outbound.FailExhausted(tx, row.WithdrawalID, row.Fence, actor)
		}

		// Safe only on the proof above: the money never left.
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
		return outbound.RequeueSigning(
			tx, row.WithdrawalID, row.Fence, retryDelay, "expired_without_inclusion")
	})
	if err != nil {
		return DeadTransaction{}, err
	}
	return dead, nil
}
