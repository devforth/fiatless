package outbound

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// unloadableClaimCode is what a parked claim records, in a safe code an
// operator can read off the row.
const unloadableClaimCode = "withdrawal_not_admitted_for_signing"

// ClaimOptions are the places the lanes' claims differ.
type ClaimOptions struct {
	// Before runs first in the claim transaction. Bitcoin returns a signing
	// whose lease lapsed before it signed anything to the queue here, so the
	// claim below can see it.
	Before func(tx *gorm.DB) error
	// CandidateFilter is an extra predicate on the candidate, ANDed into the
	// subquery as written. Bitcoin skips withdrawals an operator case fences.
	CandidateFilter string
	// ParkUnloadable commits a claim whose load failed back to the queue behind
	// the lease duration instead of rolling it back. Rolling back would undo
	// the attempt count too, and a poison row would then be claimed again on
	// the very next cycle, forever, starving everything behind it (Solana).
	ParkUnloadable bool
}

// Claim takes the next ready withdrawal under a fenced lease and hands it to
// load in the same transaction, which is where the lane reads everything its
// signing needs.
func (s *Store) Claim(
	ctx context.Context, owner string, networkIDs []uuid.UUID, leaseDuration time.Duration,
	options ClaimOptions, load func(tx *gorm.DB, lease Lease) error,
) (Lease, error) {
	if s == nil || s.db == nil || ctx == nil || owner == "" ||
		len(networkIDs) == 0 || leaseDuration <= 0 || load == nil {
		return Lease{}, ErrInvalidStore
	}
	var (
		lease      Lease
		unloadable error
	)
	err := s.transaction(ctx, func(tx *gorm.DB) error {
		if options.Before != nil {
			if err := options.Before(tx); err != nil {
				return err
			}
		}
		var claimed struct {
			WithdrawalID uuid.UUID `gorm:"column:id"`
			ProjectID    uuid.UUID `gorm:"column:project_id"`
			BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
			ChainAssetID uuid.UUID `gorm:"column:chain_asset_id"`
			Fence        int64     `gorm:"column:lease_fencing_token"`
			Attempts     int64     `gorm:"column:attempt_count"`
			ExpiresAt    time.Time `gorm:"column:lease_expires_at"`
		}
		// next_attempt_at belongs to the queued state only; the table's own
		// CHECK requires it cleared on the way out.
		result := tx.Raw(`
			UPDATE withdrawals AS target
			   SET status = 'signing', next_attempt_at = NULL,
			       lease_owner = ?, lease_acquired_at = clock_timestamp(),
			       lease_expires_at = clock_timestamp() + make_interval(secs => ? / 1000000.0),
			       lease_fencing_token = target.lease_fencing_token + 1,
			       attempt_count = target.attempt_count + 1,
			       last_attempt_at = clock_timestamp(), updated_at = clock_timestamp()
			 WHERE target.id = (
			       SELECT candidate.id
			         FROM withdrawals AS candidate
			         JOIN chain_runtime_identities AS runtime
			           ON runtime.blockchain_id = candidate.blockchain_id
			          AND runtime.namespace = ?
			          AND runtime.activated_at <= clock_timestamp()
			        WHERE candidate.blockchain_id IN ?
			          AND candidate.status = 'queued'
			          AND (candidate.next_attempt_at IS NULL OR
			               candidate.next_attempt_at <= clock_timestamp())
			          AND candidate.attempt_count < candidate.max_attempts`+options.CandidateFilter+`
			        ORDER BY candidate.created_at, candidate.id
			        FOR UPDATE SKIP LOCKED
			        LIMIT 1
			 )
			RETURNING target.id, target.project_id, target.blockchain_id,
			          target.chain_asset_id, target.lease_fencing_token,
			          target.attempt_count, target.lease_expires_at
		`, owner, leaseDuration.Microseconds(), s.lane.Namespace, networkIDs).Scan(&claimed)
		if result.Error != nil {
			return fmt.Errorf("claim %s withdrawal: %w", s.lane.Name, result.Error)
		}
		if result.RowsAffected == 0 {
			return ErrNoWork
		}
		lease = Lease{
			WithdrawalID: claimed.WithdrawalID, ProjectID: claimed.ProjectID,
			BlockchainID: claimed.BlockchainID, ChainAssetID: claimed.ChainAssetID,
			Owner: owner, FencingToken: claimed.Fence,
			AttemptCount: claimed.Attempts, ExpiresAt: claimed.ExpiresAt.UTC(),
		}
		if err := load(tx, lease); err != nil {
			if !options.ParkUnloadable {
				return err
			}
			if parkErr := s.parkUnloadableClaim(tx, lease, leaseDuration); parkErr != nil {
				return parkErr
			}
			// Committed on purpose. See ClaimOptions.ParkUnloadable.
			unloadable = err
		}
		return nil
	})
	if err != nil {
		return Lease{}, err
	}
	if unloadable != nil {
		return Lease{}, unloadable
	}
	return lease, nil
}

// parkUnloadableClaim returns a counted claim to the queue behind the lease's
// own duration: the caller already chose it as how long one attempt on this
// row may occupy the lane, and "do not come back sooner than a whole attempt
// would have taken" is the same statement.
func (s *Store) parkUnloadableClaim(tx *gorm.DB, lease Lease, leaseDuration time.Duration) error {
	result := tx.Exec(`
		UPDATE withdrawals
		   SET status = 'queued',
		       next_attempt_at = clock_timestamp() + make_interval(secs => ? / 1000000.0),
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       last_error = ?, last_error_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'signing' AND lease_fencing_token = ?
	`, leaseDuration.Microseconds(), unloadableClaimCode, lease.WithdrawalID, lease.FencingToken)
	if result.Error != nil {
		return fmt.Errorf("park the unloadable %s claim: %w", s.lane.Name, result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrStateConflict
	}
	return nil
}

// ReleaseClaim returns a claimed withdrawal to the queue after a cycle that
// produced no signed transaction, recording why in a safe code. Claim matches
// only `queued`, so without this every ordinary signing failure would strand
// the withdrawal permanently.
func (s *Store) ReleaseClaim(
	ctx context.Context, lease Lease, retryDelay time.Duration, code string,
) error {
	if s == nil || s.db == nil || ctx == nil || lease.WithdrawalID == uuid.Nil || retryDelay < 0 {
		return ErrInvalidStore
	}
	if code == "" {
		return fmt.Errorf("%w: a safe error code is required", ErrInvalidStore)
	}
	return s.transaction(ctx, func(tx *gorm.DB) error {
		return s.releaseClaim(tx, lease, retryDelay, code)
	})
}

// ReleaseUnsignedClaim is ReleaseClaim for a chain with no nonce.
//
// It refuses while THIS claim has a signed intent. The lane's prepare commits
// the intent, the holds and the started attempt together, so an error after
// that commit (an acknowledgement lost on the wire) means a transaction may be
// includable and money is held against it. Requeueing then would let a second
// signing run alongside the first, and would move the row out of the one state
// where the chain's proof of absence — which owns releasing those holds — can
// find it.
//
// Scoped to the lease's fence, not the withdrawal. An earlier episode's intent
// is already resolved (that is how the row got back to `queued`), and counting
// it would strand every retry whose node read failed: refused here, and
// invisible to recovery, which would have nothing live left to prove dead.
func (s *Store) ReleaseUnsignedClaim(
	ctx context.Context, lease Lease, retryDelay time.Duration, code string,
) error {
	if s == nil || s.db == nil || ctx == nil || lease.WithdrawalID == uuid.Nil || retryDelay < 0 {
		return ErrInvalidStore
	}
	if code == "" {
		return fmt.Errorf("%w: a safe error code is required", ErrInvalidStore)
	}
	return s.transaction(ctx, func(tx *gorm.DB) error {
		var intents int64
		if err := tx.Raw(`
			SELECT count(*) FROM signed_transaction_intents
			 WHERE withdrawal_id = ? AND withdrawal_fencing_token = ?
		`, lease.WithdrawalID, lease.FencingToken).Scan(&intents).Error; err != nil {
			return fmt.Errorf("count this claim's signed %s intents: %w", s.lane.Name, err)
		}
		if intents > 0 {
			return ErrClaimSigned
		}
		return s.releaseClaim(tx, lease, retryDelay, code)
	})
}

func (s *Store) releaseClaim(tx *gorm.DB, lease Lease, retryDelay time.Duration, code string) error {
	// last_error carries the CODE, never a raw error string: the column is
	// surfaced, and a Go error can carry an address, an amount or a node reply.
	result := tx.Exec(`
		UPDATE withdrawals
		   SET status = 'queued',
		       next_attempt_at = clock_timestamp() + make_interval(secs => ? / 1000000.0),
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       last_error = ?, last_error_at = clock_timestamp(),
		       updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'signing' AND lease_fencing_token = ?
	`, retryDelay.Microseconds(), code, lease.WithdrawalID, lease.FencingToken)
	if result.Error != nil {
		return fmt.Errorf("release the %s withdrawal claim: %w", s.lane.Name, result.Error)
	}
	if result.RowsAffected != 1 {
		// Another worker already moved it, or the lease was superseded. Either
		// way this worker has nothing left to release.
		return ErrStateConflict
	}
	return nil
}
