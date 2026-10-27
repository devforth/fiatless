package tronoutbound

import (
	"context"
	"fmt"
	"time"

	"fiatless/internal/outbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Ambiguous is not a failure: on Tron an unknown outcome becomes knowable once expiration passes.
type SendOutcome = outbound.SendOutcome

const (
	SendAccepted  = outbound.SendAccepted
	SendRejected  = outbound.SendRejected
	SendAmbiguous = outbound.SendAmbiguous
)

// A send error is ambiguous; an unaccepted send stays in `signing` until the expiry proof frees it.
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

type AdoptedTransaction struct {
	WithdrawalID              uuid.UUID
	SignedTransactionIntentID uuid.UUID
	TxHash                    string
}

// Without this a propagated ambiguous send sits in `signing`: settlement reads only broadcast and confirming.
// A reverted transaction is not adopted: the intent guard treats it as never landed and admits a re-sign.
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
		if err := s.lane.MarkBroadcast(tx, row.WithdrawalID, row.Fence, row.TxHash); err != nil {
			return err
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

type DeadTransaction struct {
	WithdrawalID              uuid.UUID
	SignedTransactionIntentID uuid.UUID
	TxHash                    string
	Expiration                time.Time
}

// The expiration is in the signed bytes, so no later block can include the transaction. The clock is the
// newest canonical block's, so a scanner that has not read past it yet answers ErrStillLive.
func (s *Store) ResolveExpiredTransaction(
	ctx context.Context,
	lease Lease,
	retryDelay time.Duration,
) (DeadTransaction, error) {
	return s.resolveDead(ctx, &lease, nil, retryDelay)
}

// Needs no lease: protect_withdrawal_lease_fence pins it in signing; replicas serialize on the row lock.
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

// owner is recorded as the releaser, not authorised against.
type recoveryScope struct {
	owner      string
	networkIDs []uuid.UUID
}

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
		// signing: rejected or unanswered; broadcast: accepted but dropped; queued: only once exhausted
		// (the generic reaper skips signed rows). The trigger runs the same proof for broadcast -> queued.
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
			   AND (withdrawal.status <> 'queued' OR
			        withdrawal.attempt_count >= withdrawal.max_attempts)
			   -- The holds are its fence's: a re-claim that has not signed yet has none, and is RequeueStrandedClaims'.
			   AND (withdrawal.status = 'queued' OR
			        intent.withdrawal_fencing_token = withdrawal.lease_fencing_token)
			   AND tron_signed_send_is_provably_absent(withdrawal.id, withdrawal.blockchain_id)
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
		// A dead worker's attempt stays open and the intent guard refuses a re-sign behind it; the proof says it cannot land.
		if err := tx.Exec(`
			UPDATE outbound_broadcast_attempts
			   SET status = 'ambiguous', safe_error_code = 'send_outcome_unrecorded',
			       completed_at = clock_timestamp(), updated_at = clock_timestamp()
			 WHERE withdrawal_id = ? AND status = 'started'
		`, row.WithdrawalID).Error; err != nil {
			return fmt.Errorf("close the Tron broadcast attempts no worker finished: %w", err)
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
			tx, row.WithdrawalID, row.Fence, retryDelay, actor, "expired_without_inclusion")
	})
	if err != nil {
		return DeadTransaction{}, err
	}
	return dead, nil
}
