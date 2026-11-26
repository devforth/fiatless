package evmoutbound

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const unsignedClaimExpiredCode = "unsigned_claim_lease_expired"

var (
	ErrInvalidUnsignedClaimRecovery = errors.New("invalid expired EVM unsigned-claim recovery")
	ErrExpiredUnsignedClaimEvidence = errors.New("expired EVM unsigned claim contains execution evidence")
	ErrUnsignedClaimRecoveryFailed  = errors.New("recover expired EVM unsigned claim failed")
)

type expiredUnsignedClaimCandidate struct {
	WithdrawalID uuid.UUID `gorm:"column:withdrawal_id"`
	BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
	ChainAssetID uuid.UUID `gorm:"column:chain_asset_id"`
	LeaseFence   int64     `gorm:"column:lease_fencing_token"`
	Now          time.Time `gorm:"column:database_now"`

	HasSignedIntent     bool `gorm:"column:has_signed_intent"`
	HasNonceAllocation  bool `gorm:"column:has_nonce_allocation"`
	HasBroadcastAttempt bool `gorm:"column:has_broadcast_attempt"`
	HasReservation      bool `gorm:"column:has_reservation"`
}

func (candidate expiredUnsignedClaimCandidate) hasExecutionEvidence() bool {
	return candidate.HasSignedIntent || candidate.HasNonceAllocation ||
		candidate.HasBroadcastAttempt || candidate.HasReservation
}

// Only leases that expired before any evidence was committed; evidence-bearing rows belong to prepared recovery.
// The last attempt requeues too: the withdrawal reaper fails it, once no recovery holds it.
func (s *Store) RecoverExpiredUnsignedClaimForNetworks(
	ctx context.Context,
	actor string,
	networkIDs []uuid.UUID,
) error {
	allowed, err := normalizeReconciliationNetworkAllowlist(networkIDs)
	if err != nil {
		return ErrInvalidUnsignedClaimRecovery
	}
	return s.recoverExpiredUnsignedClaim(ctx, actor, allowed)
}

func (s *Store) recoverExpiredUnsignedClaim(
	ctx context.Context,
	actor string,
	networkIDs []uuid.UUID,
) error {
	actor = strings.TrimSpace(actor)
	if s == nil || s.db == nil || ctx == nil || actor == "" || len(actor) > 255 {
		return ErrInvalidUnsignedClaimRecovery
	}
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		candidate, found, err := lockExpiredUnsignedClaim(tx, networkIDs)
		if err != nil || !found {
			return err
		}
		if candidate.hasExecutionEvidence() {
			return ErrExpiredUnsignedClaimEvidence
		}
		return requeueExpiredUnsignedClaim(tx, candidate)
	})
	if err == nil || errors.Is(err, ErrExpiredUnsignedClaimEvidence) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	// Wrapped, so the log names the cause.
	return fmt.Errorf("%w: %w", ErrUnsignedClaimRecoveryFailed, err)
}

func lockExpiredUnsignedClaim(
	tx *gorm.DB,
	networkIDs []uuid.UUID,
) (expiredUnsignedClaimCandidate, bool, error) {
	var candidate expiredUnsignedClaimCandidate
	result := tx.Raw(`
		WITH db_time AS MATERIALIZED (
			SELECT clock_timestamp() AS now
		)
		SELECT withdrawal.id AS withdrawal_id,
		       withdrawal.blockchain_id,
		       withdrawal.chain_asset_id,
		       withdrawal.lease_fencing_token,
		       db_time.now AS database_now,
		       EXISTS (
		           SELECT 1 FROM signed_transaction_intents AS intent
		            WHERE intent.withdrawal_id = withdrawal.id
		       ) AS has_signed_intent,
		       EXISTS (
		           SELECT 1 FROM evm_nonce_allocations AS allocation
		            WHERE allocation.withdrawal_id = withdrawal.id
		       ) AS has_nonce_allocation,
		       EXISTS (
		           SELECT 1 FROM outbound_broadcast_attempts AS attempt
		            WHERE attempt.withdrawal_id = withdrawal.id
		       ) AS has_broadcast_attempt,
		       EXISTS (
		           SELECT 1 FROM withdrawal_reservations AS reservation
		            WHERE reservation.withdrawal_id = withdrawal.id
			   ) AS has_reservation
		  FROM withdrawals AS withdrawal
		  JOIN blockchains AS blockchain
		    ON blockchain.id = withdrawal.blockchain_id
		  JOIN chains AS chain
		    ON chain.id = blockchain.chain_id
		 CROSS JOIN db_time
		 WHERE withdrawal.status = 'signing'
		   AND withdrawal.lease_expires_at IS NOT NULL
		   AND withdrawal.lease_expires_at <= db_time.now
		   AND (chain.code IN ('ethereum', 'bsc') OR chain.code ~ '^evm-[1-9][0-9]*$')
		   AND withdrawal.blockchain_id IN ?
		   AND NOT EXISTS (
		       SELECT 1 FROM outbound_reconciliation_cases AS reconciliation
		        WHERE reconciliation.withdrawal_id = withdrawal.id
		   )
		   -- The prepared recovery's, which takes one network's a pass: no error while another waits its turn.
		   AND NOT EXISTS (
		       SELECT 1 FROM outbound_broadcast_attempts AS attempt
		        WHERE attempt.withdrawal_id = withdrawal.id AND attempt.status = 'started'
		   )
		 ORDER BY CASE WHEN `+noUnsignedClaimEvidence+` THEN 0 ELSE 1 END,
		       withdrawal.lease_expires_at,
		       withdrawal.id
		 FOR UPDATE OF withdrawal SKIP LOCKED
		 LIMIT 1
	`, networkIDs).Scan(&candidate)
	if result.Error != nil {
		return expiredUnsignedClaimCandidate{}, false, fmt.Errorf("lock expired EVM unsigned claim: %w", result.Error)
	}
	found := result.RowsAffected == 1 && candidate.WithdrawalID != uuid.Nil
	if found && (candidate.BlockchainID == uuid.Nil ||
		candidate.ChainAssetID == uuid.Nil || candidate.LeaseFence <= 0 || candidate.Now.IsZero()) {
		return expiredUnsignedClaimCandidate{}, false, ErrExpiredUnsignedClaimEvidence
	}
	candidate.Now = candidate.Now.UTC()
	return candidate, found, nil
}

// Nothing of the payout aliased withdrawal was reserved, allocated, signed or sent.
const noUnsignedClaimEvidence = `NOT EXISTS (
		           SELECT 1 FROM signed_transaction_intents AS intent
		            WHERE intent.withdrawal_id = withdrawal.id
		       ) AND NOT EXISTS (
		           SELECT 1 FROM evm_nonce_allocations AS allocation
		            WHERE allocation.withdrawal_id = withdrawal.id
		       ) AND NOT EXISTS (
		           SELECT 1 FROM outbound_broadcast_attempts AS attempt
		            WHERE attempt.withdrawal_id = withdrawal.id
		       ) AND NOT EXISTS (
		           SELECT 1 FROM withdrawal_reservations AS reservation
		            WHERE reservation.withdrawal_id = withdrawal.id
		       )`

// Decides here, not at the lock: a preparation committing during the lock never updates the row it re-checks.
func requeueExpiredUnsignedClaim(tx *gorm.DB, candidate expiredUnsignedClaimCandidate) error {
	result := tx.Exec(`
		UPDATE withdrawals AS withdrawal
		   SET status = 'queued',
		       next_attempt_at = ?,
		       lease_owner = NULL,
		       lease_acquired_at = NULL,
		       lease_expires_at = NULL,
		       last_error = ?,
		       last_error_at = ?,
		       updated_at = ?
		 WHERE id = ?
		   AND status = 'signing'
		   AND lease_fencing_token = ?
		   AND lease_expires_at <= ?
		   AND `+noUnsignedClaimEvidence+`
	`, candidate.Now, unsignedClaimExpiredCode, candidate.Now, candidate.Now,
		candidate.WithdrawalID, candidate.LeaseFence, candidate.Now)
	if result.Error != nil {
		return fmt.Errorf("requeue expired EVM unsigned claim: %w", result.Error)
	}
	// Unmoved: evidence committed during the lock; the next pass leaves it to the prepared recovery or reports it.
	return nil
}
