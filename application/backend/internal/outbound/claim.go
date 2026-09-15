package outbound

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// unloadableClaimCode is what a parked claim records as its safe error code.
const unloadableClaimCode = "withdrawal_not_admitted_for_signing"

// ExecutionSource is the FROM…FOR SHARE half of the statement each lane runs to
// re-read its claimed withdrawal. Only the SELECT list and the asset-standard
// predicate differ by chain, so everything that decides whether the withdrawal
// may be signed at all is this one text: the chain is active, the asset's state
// is active and withdraw-enabled at the withdrawal's own allowlist revision, a
// native asset with decimals exists, a signer binding is activated, and the row
// still carries this claim's status, owner and fencing token. The FOR SHARE
// holds those five rows against a concurrent admission change for the rest of
// the transaction — read-shared, never FOR UPDATE: the settling and reorg paths
// take the withdrawal FOR UPDATE, and taking it here too would serialise them
// behind signing.
//
// assetPredicate is ANDed into the chain_assets join as written, so it is a
// package-level SQL fragment in the calling lane, never caller input. The five
// placeholders bind ExecutionArgs, in order.
func ExecutionSource(assetPredicate string) string {
	return `
		  FROM withdrawals AS withdrawal
		  JOIN blockchains AS blockchain ON blockchain.id = withdrawal.blockchain_id
		  JOIN chains AS chain ON chain.id = blockchain.chain_id AND chain.is_active
		  JOIN chain_assets AS asset
		    ON asset.id = withdrawal.chain_asset_id
		   AND asset.blockchain_id = withdrawal.blockchain_id` + assetPredicate + `
		  JOIN chain_asset_states AS asset_state
		    ON asset_state.chain_asset_id = asset.id
		   AND asset_state.state = 'active'
		   AND asset_state.withdraw_enabled
		   AND asset_state.allowlist_revision = withdrawal.allowlist_revision
		  JOIN chain_assets AS native_asset
		    ON native_asset.blockchain_id = withdrawal.blockchain_id
		   AND native_asset.coin_id = chain.native_coin_id
		   AND native_asset.standard = 'native'
		   AND native_asset.decimals IS NOT NULL
		  JOIN chain_signer_bindings AS signer
		    ON signer.blockchain_id = withdrawal.blockchain_id
		   AND signer.activated_at <= clock_timestamp()
		 WHERE withdrawal.id = ?
		   AND withdrawal.project_id = ?
		   AND withdrawal.blockchain_id = ?
		   AND withdrawal.status = 'signing'
		   AND withdrawal.lease_owner = ?
		   AND withdrawal.lease_fencing_token = ?
		 FOR SHARE OF withdrawal, asset, asset_state, native_asset, signer
	`
}

// ExecutionArgs binds ExecutionSource's placeholders, in order.
func ExecutionArgs(lease Lease) []any {
	return []any{lease.WithdrawalID, lease.ProjectID, lease.BlockchainID,
		lease.Owner, lease.FencingToken}
}

// ClaimOptions are the places the lanes' claims differ.
type ClaimOptions struct {
	// Before runs first in the claim transaction (Bitcoin returns lapsed
	// signings to the queue here so the claim can see them).
	Before func(tx *gorm.DB) error
	// CandidateFilter is an extra predicate ANDed into the candidate subquery
	// as written (Bitcoin skips operator-fenced withdrawals).
	CandidateFilter string
	// ParkUnloadable commits a claim whose load failed back to the queue
	// instead of rolling back, which would undo the attempt count and reclaim
	// a poison row every cycle (Solana).
	ParkUnloadable bool
}

// Claim takes the next ready withdrawal under a fenced lease and hands it to
// load in the same transaction.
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
		// ck_withdrawals_queue requires next_attempt_at NULL outside `queued`.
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
			          AND candidate.attempt_count < candidate.max_attempts
			          -- DO NOT SPEND AN ATTEMPT ON A PRECONDITION. A claim
			          -- increments attempt_count, and
			          -- enforce_healthy_canonical_checkpoint_for_reservation
			          -- then refuses the reservation outright when the scanner
			          -- is behind the head -- correct back-pressure, we do not
			          -- spend while blind. But the attempt was already spent, so
			          -- a routine restart burned all ten in minutes and
			          -- withdrawalreaper marked a payout
			          -- failed/attempts_exhausted with failure_retryable=false.
			          -- Observed exactly that: a 5 TRX payout died permanently
			          -- because a redeploy left the scanner ~12k blocks behind.
			          --
			          -- So the same condition is asked BEFORE claiming, where it
			          -- makes the withdrawal wait instead of fail. This mirrors
			          -- that trigger clause for clause; the trigger stays the
			          -- authoritative fence, this is only the gate that stops a
			          -- wait from being recorded as a failed delivery.
			          --
			          -- Safe to apply unconditionally: the trigger only fences a
			          -- CANONICAL network, and one of its own disjuncts is an
			          -- activated chain_runtime_identities row -- which the JOIN
			          -- above already requires. Every candidate this query can
			          -- reach is therefore canonical, so this excludes nothing
			          -- the trigger would have admitted.
			          AND EXISTS (
			              SELECT 1
			                FROM chain_sync_checkpoints AS checkpoint
			               WHERE checkpoint.blockchain_id = candidate.blockchain_id
			                 AND checkpoint.stream ~ '^live:[a-z0-9-]+:canonical:v1$'
			                 AND checkpoint.allowlist_revision = candidate.allowlist_revision
			                 AND checkpoint.version > 0
			                 AND checkpoint.next_position > 0
			                 AND checkpoint.last_block_id IS NOT NULL
			                 AND checkpoint.last_block_hash IS NOT NULL
			                 AND btrim(checkpoint.last_block_hash) <> ''
			                 AND checkpoint.node_heads_observed_at IS NOT NULL
			                 AND checkpoint.last_successful_scan_at IS NOT NULL
			                 AND checkpoint.scanner_stale IS FALSE
			                 AND checkpoint.scanner_lag = 0
			                 AND checkpoint.halted_at IS NULL
			                 AND checkpoint.halt_reason IS NULL
			                 AND checkpoint.last_error IS NULL
			          )`+options.CandidateFilter+`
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
			// Committed; see ClaimOptions.ParkUnloadable.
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
// own duration: one attempt's worth of time before it comes back.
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
// produced no signed transaction, recording a safe code. Claim matches only
// `queued`, so without it every signing failure would strand the row.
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

// ReleaseUnsignedClaim is ReleaseClaim for a chain with no nonce. It refuses
// while this claim's fence has a signed intent: the intent, holds and started
// attempt committed together, so a transaction may be includable and the
// chain's proof of absence owns the row. Scoped to the fence, not the
// withdrawal: an earlier episode's intent is already resolved, and counting it
// would strand every retry whose node read failed.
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

// FailUnsignedClaim closes a claimed withdrawal that can never be delivered as
// claimed -- the project cannot cover it -- instead of returning it to the
// queue to spend its remaining attempts on the same answer. Like
// ReleaseUnsignedClaim it refuses while this claim's fence has a signed intent,
// because that row belongs to the chain's proof of absence. No hold is
// released here: the holds, the intent and the attempt commit together, so the
// reservation that refused took every hold of this episode down with it, and an
// earlier episode's holds are behind an intent this function refuses on. Only
// `signing` under this fence is closed, so a lease that was lost cannot fail
// somebody else's episode.
func (s *Store) FailUnsignedClaim(ctx context.Context, lease Lease, code, message string) error {
	if s == nil || s.db == nil || ctx == nil || lease.WithdrawalID == uuid.Nil {
		return ErrInvalidStore
	}
	message = strings.TrimSpace(message)
	if code == "" || message == "" || len(message) > 500 {
		return fmt.Errorf("%w: a safe failure code and message are required", ErrInvalidStore)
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
		result := tx.Exec(`
			UPDATE withdrawals
			   SET status = 'failed', failure_code = ?, failure_message = ?,
			       failure_retryable = FALSE, next_attempt_at = NULL,
			       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
			       last_error = ?, last_error_at = clock_timestamp(),
			       completed_at = clock_timestamp(), updated_at = clock_timestamp()
			 WHERE id = ? AND status = 'signing' AND lease_fencing_token = ?
		`, code, message, code, lease.WithdrawalID, lease.FencingToken)
		if result.Error != nil {
			return fmt.Errorf("fail the %s withdrawal before signing: %w", s.lane.Name, result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrStateConflict
		}
		return nil
	})
}

func (s *Store) releaseClaim(tx *gorm.DB, lease Lease, retryDelay time.Duration, code string) error {
	// last_error carries the code, never a raw error: the column is surfaced.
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
		return ErrStateConflict
	}
	return nil
}
