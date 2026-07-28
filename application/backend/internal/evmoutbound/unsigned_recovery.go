package evmoutbound

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	unsignedClaimExpiredCode   = "unsigned_claim_lease_expired"
	unsignedClaimExhaustedCode = "withdrawal_attempts_exhausted"

	unsignedClaimRetryEvent = "withdrawal.retry_scheduled"
)

var (
	ErrInvalidUnsignedClaimRecovery = errors.New("invalid expired EVM unsigned-claim recovery")
	ErrExpiredUnsignedClaimEvidence = errors.New("expired EVM unsigned claim contains execution evidence")
	ErrUnsignedClaimRecoveryFailed  = errors.New("recover expired EVM unsigned claim failed")
)

type expiredUnsignedClaimCandidate struct {
	WithdrawalID uuid.UUID `gorm:"column:withdrawal_id"`
	ProjectID    uuid.UUID `gorm:"column:project_id"`
	BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
	ChainAssetID uuid.UUID `gorm:"column:chain_asset_id"`
	LeaseFence   int64     `gorm:"column:lease_fencing_token"`
	AttemptCount int       `gorm:"column:attempt_count"`
	MaxAttempts  int       `gorm:"column:max_attempts"`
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

// RecoverExpiredUnsignedClaim reclaims one signing lease that expired before
// any reservation, nonce, signature, or network-attempt evidence was committed.
// Evidence-bearing rows are never changed here; prepared recovery or an
// operator must classify them instead.
func (s *Store) RecoverExpiredUnsignedClaim(ctx context.Context, actor string) error {
	return s.recoverExpiredUnsignedClaim(ctx, actor, nil)
}

// RecoverExpiredUnsignedClaimForNetworks limits unsigned crash recovery to
// the exact runtime EVM networks owned by the caller. An empty allowlist is
// invalid and can never widen to all networks.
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
	allNetworks := len(networkIDs) == 0
	if allNetworks {
		networkIDs = []uuid.UUID{uuid.Nil}
	}

	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		candidate, found, err := lockExpiredUnsignedClaim(tx, allNetworks, networkIDs)
		if err != nil || !found {
			return err
		}
		if candidate.hasExecutionEvidence() {
			return ErrExpiredUnsignedClaimEvidence
		}

		status := "queued"
		reasonCode := unsignedClaimExpiredCode
		if candidate.AttemptCount >= candidate.MaxAttempts {
			status = "failed"
			reasonCode = unsignedClaimExhaustedCode
		}
		if err := transitionExpiredUnsignedClaim(tx, candidate, status, reasonCode); err != nil {
			return err
		}
		if status == "failed" {
			// The terminal event belongs to the transition, and the
			// migration-98 trigger writes it in this same transaction as
			// `withdrawal.attempts_exhausted` — with the amount and asset this
			// lane's payload omitted. Emitting a second `withdrawal.failed`
			// here would tell the merchant twice that one withdrawal ended.
			return nil
		}
		return appendExpiredUnsignedClaimEvent(
			tx, candidate, unsignedClaimRetryEvent, status, reasonCode)
	})
	if err == nil || errors.Is(err, ErrExpiredUnsignedClaimEvidence) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return ErrUnsignedClaimRecoveryFailed
}

func lockExpiredUnsignedClaim(
	tx *gorm.DB,
	allNetworks bool,
	networkIDs []uuid.UUID,
) (expiredUnsignedClaimCandidate, bool, error) {
	var candidate expiredUnsignedClaimCandidate
	result := tx.Raw(`
		WITH db_time AS MATERIALIZED (
			SELECT clock_timestamp() AS now
		)
		SELECT withdrawal.id AS withdrawal_id,
		       withdrawal.project_id,
		       withdrawal.blockchain_id,
		       withdrawal.chain_asset_id,
		       withdrawal.lease_fencing_token,
		       withdrawal.attempt_count,
		       withdrawal.max_attempts,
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
		   AND (? OR withdrawal.blockchain_id IN ?)
		   AND NOT EXISTS (
		       SELECT 1 FROM outbound_reconciliation_cases AS reconciliation
		        WHERE reconciliation.withdrawal_id = withdrawal.id
		   )
		 ORDER BY CASE WHEN
		       NOT EXISTS (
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
		       ) THEN 0 ELSE 1 END,
		       withdrawal.lease_expires_at,
		       withdrawal.id
		 FOR UPDATE OF withdrawal SKIP LOCKED
		 LIMIT 1
	`, allNetworks, networkIDs).Scan(&candidate)
	if result.Error != nil {
		return expiredUnsignedClaimCandidate{}, false, fmt.Errorf("lock expired EVM unsigned claim: %w", result.Error)
	}
	found := result.RowsAffected == 1 && candidate.WithdrawalID != uuid.Nil
	if found && (candidate.ProjectID == uuid.Nil || candidate.BlockchainID == uuid.Nil ||
		candidate.ChainAssetID == uuid.Nil || candidate.LeaseFence <= 0 ||
		candidate.AttemptCount <= 0 || candidate.MaxAttempts <= 0 || candidate.Now.IsZero()) {
		return expiredUnsignedClaimCandidate{}, false, ErrExpiredUnsignedClaimEvidence
	}
	candidate.Now = candidate.Now.UTC()
	return candidate, found, nil
}

func transitionExpiredUnsignedClaim(
	tx *gorm.DB,
	candidate expiredUnsignedClaimCandidate,
	status, reasonCode string,
) error {
	var result *gorm.DB
	if status == "failed" {
		result = tx.Exec(`
			UPDATE withdrawals
			   SET status = 'failed',
			       next_attempt_at = NULL,
			       lease_owner = NULL,
			       lease_acquired_at = NULL,
			       lease_expires_at = NULL,
			       last_error = ?,
			       last_error_at = ?,
			       failure_code = ?,
			       failure_message = 'Withdrawal preparation attempts were exhausted.',
			       failure_retryable = FALSE,
			       completed_at = ?,
			       updated_at = ?
			 WHERE id = ?
			   AND status = 'signing'
			   AND lease_fencing_token = ?
			   AND lease_expires_at <= ?
		`, reasonCode, candidate.Now, reasonCode, candidate.Now, candidate.Now,
			candidate.WithdrawalID, candidate.LeaseFence, candidate.Now)
	} else {
		result = tx.Exec(`
			UPDATE withdrawals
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
		`, candidate.Now, reasonCode, candidate.Now, candidate.Now,
			candidate.WithdrawalID, candidate.LeaseFence, candidate.Now)
	}
	if result.Error != nil {
		return fmt.Errorf("transition expired EVM unsigned claim: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrExpiredUnsignedClaimEvidence
	}
	return nil
}

type expiredUnsignedClaimPayload struct {
	WithdrawalID string `json:"withdrawal_id"`
	NetworkID    string `json:"network_id"`
	AssetID      string `json:"asset_id"`
	Status       string `json:"status"`
	ReasonCode   string `json:"reason_code"`
	AttemptCount int    `json:"attempt_count"`
	MaxAttempts  int    `json:"max_attempts"`
}

func appendExpiredUnsignedClaimEvent(
	tx *gorm.DB,
	candidate expiredUnsignedClaimCandidate,
	eventType, status, reasonCode string,
) error {
	payload, err := json.Marshal(expiredUnsignedClaimPayload{
		WithdrawalID: candidate.WithdrawalID.String(),
		NetworkID:    candidate.BlockchainID.String(), AssetID: candidate.ChainAssetID.String(),
		Status: status, ReasonCode: reasonCode,
		AttemptCount: candidate.AttemptCount, MaxAttempts: candidate.MaxAttempts,
	})
	if err != nil {
		return errors.New("encode expired EVM unsigned-claim event")
	}
	id := expiredUnsignedClaimEventID(candidate.WithdrawalID, candidate.LeaseFence, status)
	deduplicationKey := fmt.Sprintf(
		"withdrawal:%s:%s:unsigned_claim:%d",
		candidate.WithdrawalID, eventType, candidate.LeaseFence,
	)
	result := tx.Exec(`
		INSERT INTO outbox_events (
			id, project_id, deduplication_key, event_type, aggregate_type,
			aggregate_id, schema_version, payload, occurred_at, available_at, created_at
		) VALUES (?, ?, ?, ?, 'withdrawal', ?, 1, ?::jsonb, ?, ?, ?)
	`, id, candidate.ProjectID, deduplicationKey, eventType,
		candidate.WithdrawalID.String(), string(payload), candidate.Now, candidate.Now, candidate.Now)
	if result.Error != nil {
		return fmt.Errorf("append expired EVM unsigned-claim event: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return errors.New("append expired EVM unsigned-claim event: no row inserted")
	}
	return nil
}

func expiredUnsignedClaimEventID(withdrawalID uuid.UUID, leaseFence int64, status string) uuid.UUID {
	identity := fmt.Sprintf("fiatless:evm:unsigned-claim-recovery:%s:%d:%s", withdrawalID, leaseFence, status)
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(identity))
}
