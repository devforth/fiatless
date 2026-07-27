package evmoutbound

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

var (
	ErrInvalidBroadcastResult = errors.New("invalid EVM broadcast result")
	ErrBroadcastConflict      = errors.New("EVM broadcast result conflicts with persisted state")
)

const (
	broadcastAttemptInitialSafeContext   = `{"exact_persisted_bytes":true,"phase":"prepared_for_send"}`
	broadcastAttemptAcceptedSafeContext  = `{"exact_persisted_bytes":true,"phase":"send_accepted"}`
	broadcastAttemptAmbiguousSafeContext = `{"exact_persisted_bytes":true,"phase":"send_outcome_ambiguous"}`
	broadcastAttemptDeferredSafeContext  = `{"exact_persisted_bytes":true,"network_send_attempted":false,"phase":"canonical_send_deferred"}`
	canonicalSendDeferredCode            = "canonical_send_deferred"
)

// AcceptBroadcast records a provider acknowledgement only when it names the
// exact hash computed from the immutable signed bytes. It is safe to replay
// the same prepared attempt and provider result.
func (s *Store) AcceptBroadcast(
	ctx context.Context,
	prepared PreparedSignedAttempt,
	providerTxHash string,
) error {
	if !validPreparedBroadcast(prepared) || !canonicalEVMTransactionHash(providerTxHash) {
		return ErrInvalidBroadcastResult
	}

	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		state, err := lockBroadcastTransition(tx, prepared)
		if err != nil {
			return err
		}
		if providerTxHash != state.IntentTxHash || prepared.TxHash != state.IntentTxHash {
			return ErrBroadcastConflict
		}

		switch state.AttemptStatus {
		case "accepted":
			return acceptedBroadcastReplay(tx, prepared, state)
		case "started":
			if !state.readyForInitialTransition() {
				return ErrBroadcastConflict
			}
		default:
			return ErrBroadcastConflict
		}

		now, err := broadcastDatabaseTime(tx)
		if err != nil {
			return err
		}
		if err := markBroadcastAttemptAccepted(tx, prepared, state, now); err != nil {
			return err
		}
		if err := markBroadcastAllocationAccepted(tx, prepared, state, now); err != nil {
			return err
		}
		if err := markWithdrawalBroadcast(tx, prepared, state, now); err != nil {
			return err
		}
		return appendWithdrawalBroadcastEvent(tx, prepared, state, now)
	})
}

// MarkBroadcastAmbiguous records every RPC error or crash-after-send boundary
// as reconciliation work. Signed evidence and both balance holds remain live.
func (s *Store) MarkBroadcastAmbiguous(
	ctx context.Context,
	prepared PreparedSignedAttempt,
	safeErrorCode string,
) error {
	if !validPreparedBroadcast(prepared) || !validSafeCode(safeErrorCode) {
		return ErrInvalidBroadcastResult
	}

	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		state, err := lockBroadcastTransition(tx, prepared)
		if err != nil {
			return err
		}

		switch state.AttemptStatus {
		case "ambiguous":
			return ambiguousBroadcastReplay(tx, prepared, state, safeErrorCode)
		case "started":
			if !state.readyForInitialTransition() {
				return ErrBroadcastConflict
			}
		default:
			return ErrBroadcastConflict
		}

		now, err := broadcastDatabaseTime(tx)
		if err != nil {
			return err
		}
		if err := markBroadcastAttemptAmbiguous(tx, prepared, safeErrorCode, now); err != nil {
			return err
		}
		if err := markBroadcastAllocationAmbiguous(tx, prepared, state, now); err != nil {
			return err
		}
		return appendBroadcastReconciliationCase(tx, prepared, state, safeErrorCode, now)
	})
}

// DeferInitialBroadcast records that final database authorization denied the
// network call. Signed bytes, nonce ownership, and exact holds remain durable,
// but the attempt is explicitly rejected as never sent rather than mislabeled
// ambiguous. Reconciliation may retry the exact bytes after admission recovers.
func (s *Store) DeferInitialBroadcast(
	ctx context.Context,
	prepared PreparedSignedAttempt,
	delay time.Duration,
) error {
	if !validPreparedBroadcast(prepared) || delay < 0 || delay > maxReconciliationRetryDelay {
		return ErrInvalidBroadcastResult
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		state, err := lockBroadcastTransition(tx, prepared)
		if err != nil {
			return err
		}
		if state.AttemptStatus == "rejected" {
			return verifyDeferredInitialBroadcastReplay(tx, prepared, state, delay)
		}
		if state.AttemptStatus != "started" || !state.readyForInitialTransition() {
			return ErrBroadcastConflict
		}
		now, err := broadcastDatabaseTime(tx)
		if err != nil {
			return err
		}
		if err := markInitialBroadcastDeferred(tx, prepared, now); err != nil {
			return err
		}
		if err := markBroadcastAllocationAmbiguous(tx, prepared, state, now); err != nil {
			return err
		}
		return appendDeferredBroadcastReconciliationCase(tx, prepared, state, delay, now)
	})
}

func verifyDeferredInitialBroadcastReplay(
	tx *gorm.DB,
	prepared PreparedSignedAttempt,
	state broadcastTransitionState,
	delay time.Duration,
) error {
	if !state.AttemptDeferredContext || state.AttemptProviderRef != nil ||
		state.AttemptSafeErrorCode == nil || *state.AttemptSafeErrorCode != canonicalSendDeferredCode ||
		state.AttemptCompletedAt == nil || state.AttemptReconciliationID != nil ||
		state.AllocationStatus != "reconciliation_required" || state.AllocationBroadcastAt != nil ||
		state.WithdrawalStatus != "signing" || state.WithdrawalTxHash != nil ||
		state.WithdrawalBroadcastAt != nil || state.PrincipalReservationStatus != "active" ||
		state.FeeReservationStatus != "active" {
		return ErrBroadcastConflict
	}
	var exact bool
	result := tx.Raw(`
		SELECT EXISTS (
			SELECT 1
			  FROM outbound_reconciliation_cases
			 WHERE id = ?
			   AND project_id = ?
			   AND blockchain_id = ?
			   AND withdrawal_id = ?
			   AND signed_transaction_intent_id = ?
			   AND broadcast_attempt_id = ?
			   AND generation = 1
			   AND reason_code = 'canonical_admission_deferred'
			   AND status = 'pending'
			   AND attempt_count = 0 AND max_attempts = 20
			   AND next_attempt_at = CAST(? AS timestamptz) + (? * INTERVAL '1 microsecond')
			   AND lease_fencing_token = 0
			   AND last_safe_error_code = ?
			   AND last_error_at = ?
			   AND safe_context = ?::jsonb
			   AND created_by = ?
			   AND created_at = ? AND updated_at = ?
		)
	`, deterministicBroadcastUUID("reconciliation", prepared.BroadcastAttemptID),
		state.IntentProjectID, state.IntentBlockchainID, prepared.WithdrawalID,
		prepared.SignedTransactionIntentID, prepared.BroadcastAttemptID,
		*state.AttemptCompletedAt, delay.Microseconds(), canonicalSendDeferredCode,
		*state.AttemptCompletedAt, broadcastAttemptDeferredSafeContext,
		state.AttemptWorker, *state.AttemptCompletedAt, *state.AttemptCompletedAt).Scan(&exact)
	if result.Error != nil {
		return fmt.Errorf("verify deferred EVM broadcast replay: %w", result.Error)
	}
	if !exact {
		return ErrBroadcastConflict
	}
	return nil
}

type broadcastTransitionState struct {
	AttemptID               uuid.UUID  `gorm:"column:attempt_id"`
	AttemptToken            uuid.UUID  `gorm:"column:attempt_token"`
	AttemptNumber           int        `gorm:"column:attempt_number"`
	AttemptStatus           string     `gorm:"column:attempt_status"`
	AttemptProvider         string     `gorm:"column:attempt_provider"`
	AttemptWorker           string     `gorm:"column:attempt_worker"`
	AttemptFence            int64      `gorm:"column:attempt_fence"`
	AttemptInitialContext   bool       `gorm:"column:attempt_initial_context"`
	AttemptAcceptedContext  bool       `gorm:"column:attempt_accepted_context"`
	AttemptAmbiguousContext bool       `gorm:"column:attempt_ambiguous_context"`
	AttemptDeferredContext  bool       `gorm:"column:attempt_deferred_context"`
	AttemptProviderRef      *string    `gorm:"column:attempt_provider_reference"`
	AttemptSafeErrorCode    *string    `gorm:"column:attempt_safe_error_code"`
	AttemptCompletedAt      *time.Time `gorm:"column:attempt_completed_at"`
	AttemptReconciliationID *uuid.UUID `gorm:"column:attempt_reconciliation_id"`
	AttemptStartedAt        time.Time  `gorm:"column:attempt_started_at"`

	IntentID           uuid.UUID `gorm:"column:intent_id"`
	IntentProjectID    uuid.UUID `gorm:"column:intent_project_id"`
	IntentBlockchainID uuid.UUID `gorm:"column:intent_blockchain_id"`
	IntentAssetID      uuid.UUID `gorm:"column:intent_asset_id"`
	IntentProtocol     string    `gorm:"column:intent_protocol"`
	IntentTxHash       string    `gorm:"column:intent_tx_hash"`
	IntentDigest       []byte    `gorm:"column:intent_digest"`
	IntentFence        int64     `gorm:"column:intent_fence"`
	IntentSignedAt     time.Time `gorm:"column:intent_signed_at"`

	AllocationID          uuid.UUID  `gorm:"column:allocation_id"`
	NonceStateID          uuid.UUID  `gorm:"column:nonce_state_id"`
	AllocationFence       int64      `gorm:"column:allocation_fence"`
	AllocationNonce       string     `gorm:"column:allocation_nonce"`
	AllocationStatus      string     `gorm:"column:allocation_status"`
	AllocationSignedAt    *time.Time `gorm:"column:allocation_signed_at"`
	AllocationBroadcastAt *time.Time `gorm:"column:allocation_broadcast_at"`
	AllocationOwner       string     `gorm:"column:allocation_owner"`
	AllocationWorkerFence int64      `gorm:"column:allocation_worker_fence"`

	WithdrawalID          uuid.UUID  `gorm:"column:withdrawal_id"`
	WithdrawalProjectID   uuid.UUID  `gorm:"column:withdrawal_project_id"`
	WithdrawalBlockchain  uuid.UUID  `gorm:"column:withdrawal_blockchain_id"`
	WithdrawalAssetID     uuid.UUID  `gorm:"column:withdrawal_asset_id"`
	WithdrawalStatus      string     `gorm:"column:withdrawal_status"`
	WithdrawalFence       int64      `gorm:"column:withdrawal_fence"`
	WithdrawalLeaseOwner  *string    `gorm:"column:withdrawal_lease_owner"`
	WithdrawalTxHash      *string    `gorm:"column:withdrawal_tx_hash"`
	WithdrawalBroadcastAt *time.Time `gorm:"column:withdrawal_broadcast_at"`

	PrincipalReservationID     uuid.UUID `gorm:"column:principal_reservation_id"`
	PrincipalReservationToken  uuid.UUID `gorm:"column:principal_reservation_token"`
	PrincipalReservationStatus string    `gorm:"column:principal_reservation_status"`
	PrincipalReservationAmount string    `gorm:"column:principal_reservation_amount"`
	PrincipalReservationFence  int64     `gorm:"column:principal_reservation_fence"`
	FeeReservationID           uuid.UUID `gorm:"column:fee_reservation_id"`
	FeeReservationToken        uuid.UUID `gorm:"column:fee_reservation_token"`
	FeeReservationStatus       string    `gorm:"column:fee_reservation_status"`
	FeeReservationAmount       string    `gorm:"column:fee_reservation_amount"`
	FeeReservationFence        int64     `gorm:"column:fee_reservation_fence"`
}

func lockBroadcastTransition(
	tx *gorm.DB,
	prepared PreparedSignedAttempt,
) (broadcastTransitionState, error) {
	var state broadcastTransitionState
	result := tx.Raw(`
		SELECT attempt.id AS attempt_id,
		       attempt.attempt_token,
		       attempt.attempt_number,
		       attempt.status AS attempt_status,
		       attempt.provider AS attempt_provider,
		       attempt.worker_id AS attempt_worker,
		       attempt.withdrawal_fencing_token AS attempt_fence,
		       attempt.safe_context = ?::jsonb AS attempt_initial_context,
		       attempt.safe_context = ?::jsonb AS attempt_accepted_context,
		       attempt.safe_context = ?::jsonb AS attempt_ambiguous_context,
		       attempt.safe_context = ?::jsonb AS attempt_deferred_context,
		       attempt.provider_reference AS attempt_provider_reference,
		       attempt.safe_error_code AS attempt_safe_error_code,
		       attempt.completed_at AS attempt_completed_at,
		       attempt.reconciliation_case_id AS attempt_reconciliation_id,
		       attempt.started_at AS attempt_started_at,
		       intent.id AS intent_id,
		       intent.project_id AS intent_project_id,
		       intent.blockchain_id AS intent_blockchain_id,
		       intent.chain_asset_id AS intent_asset_id,
		       intent.protocol AS intent_protocol,
		       intent.tx_hash AS intent_tx_hash,
		       intent.signed_transaction_sha256 AS intent_digest,
		       intent.withdrawal_fencing_token AS intent_fence,
		       intent.signed_at AS intent_signed_at,
		       allocation.id AS allocation_id,
		       allocation.nonce_state_id,
		       allocation.allocation_fencing_token AS allocation_fence,
		       allocation.nonce::text AS allocation_nonce,
		       allocation.status AS allocation_status,
		       allocation.signed_at AS allocation_signed_at,
		       allocation.broadcast_at AS allocation_broadcast_at,
		       allocation.allocated_by AS allocation_owner,
		       allocation.withdrawal_fencing_token AS allocation_worker_fence,
		       withdrawal.id AS withdrawal_id,
		       withdrawal.project_id AS withdrawal_project_id,
		       withdrawal.blockchain_id AS withdrawal_blockchain_id,
		       withdrawal.chain_asset_id AS withdrawal_asset_id,
		       withdrawal.status AS withdrawal_status,
		       withdrawal.lease_fencing_token AS withdrawal_fence,
		       withdrawal.lease_owner AS withdrawal_lease_owner,
		       withdrawal.tx_hash AS withdrawal_tx_hash,
		       withdrawal.broadcast_at AS withdrawal_broadcast_at,
		       principal.id AS principal_reservation_id,
		       principal.reservation_token AS principal_reservation_token,
		       principal.status AS principal_reservation_status,
		       principal.amount::text AS principal_reservation_amount,
		       principal.withdrawal_fencing_token AS principal_reservation_fence,
		       fee.id AS fee_reservation_id,
		       fee.reservation_token AS fee_reservation_token,
		       fee.status AS fee_reservation_status,
		       fee.amount::text AS fee_reservation_amount,
		       fee.withdrawal_fencing_token AS fee_reservation_fence
		  FROM outbound_broadcast_attempts AS attempt
		  JOIN signed_transaction_intents AS intent
		    ON intent.id = attempt.signed_transaction_intent_id
		   AND intent.withdrawal_id = attempt.withdrawal_id
		   AND intent.blockchain_id = attempt.blockchain_id
		  JOIN evm_nonce_allocations AS allocation
		    ON allocation.id = intent.evm_nonce_allocation_id
		   AND allocation.withdrawal_id = intent.withdrawal_id
		   AND allocation.blockchain_id = intent.blockchain_id
		  JOIN evm_account_nonce_states AS nonce_state
		    ON nonce_state.id = allocation.nonce_state_id
		   AND nonce_state.blockchain_id = allocation.blockchain_id
		   AND nonce_state.address = allocation.address
		  JOIN withdrawals AS withdrawal
		    ON withdrawal.id = intent.withdrawal_id
		   AND withdrawal.project_id = intent.project_id
		   AND withdrawal.blockchain_id = intent.blockchain_id
		   AND withdrawal.chain_asset_id = intent.chain_asset_id
		  JOIN withdrawal_reservations AS principal
		    ON principal.withdrawal_id = withdrawal.id
		   AND principal.project_id = withdrawal.project_id
		   AND principal.blockchain_id = withdrawal.blockchain_id
		   AND principal.purpose = 'principal'
		   AND principal.id = ?
		   AND principal.reservation_token = ?
		  JOIN withdrawal_reservations AS fee
		    ON fee.withdrawal_id = withdrawal.id
		   AND fee.project_id = withdrawal.project_id
		   AND fee.blockchain_id = withdrawal.blockchain_id
		   AND fee.purpose = 'network_fee'
		   AND fee.id = ?
		   AND fee.reservation_token = ?
		 WHERE attempt.id = ?
		   AND attempt.attempt_token = ?
		   AND intent.id = ?
		   AND allocation.id = ?
		   AND nonce_state.id = ?
		 FOR UPDATE OF attempt, intent, allocation, nonce_state, withdrawal, principal, fee
	`, broadcastAttemptInitialSafeContext, broadcastAttemptAcceptedSafeContext,
		broadcastAttemptAmbiguousSafeContext, broadcastAttemptDeferredSafeContext,
		prepared.PrincipalReservationID, prepared.PrincipalReservationToken,
		prepared.FeeReservationID, prepared.FeeReservationToken,
		prepared.BroadcastAttemptID, prepared.BroadcastAttemptToken,
		prepared.SignedTransactionIntentID, prepared.NonceAllocationID,
		prepared.NonceStateID).Scan(&state)
	if result.Error != nil {
		return broadcastTransitionState{}, fmt.Errorf("lock EVM broadcast transition: %w", result.Error)
	}
	if result.RowsAffected != 1 || !state.matchesPrepared(prepared) {
		return broadcastTransitionState{}, ErrBroadcastConflict
	}
	return state, nil
}

func (state broadcastTransitionState) matchesPrepared(prepared PreparedSignedAttempt) bool {
	return state.AttemptID == prepared.BroadcastAttemptID &&
		state.AttemptToken == prepared.BroadcastAttemptToken &&
		state.AttemptNumber == prepared.AttemptNumber &&
		state.AttemptProvider == prepared.ProviderID &&
		state.AttemptStartedAt.Equal(prepared.BroadcastStartedAt) &&
		state.IntentID == prepared.SignedTransactionIntentID &&
		state.IntentProtocol == "evm" &&
		state.IntentTxHash == prepared.TxHash &&
		bytes.Equal(state.IntentDigest, prepared.SignedTransactionSHA256[:]) &&
		state.IntentSignedAt.Equal(prepared.SignedAt) &&
		state.AllocationID == prepared.NonceAllocationID &&
		state.NonceStateID == prepared.NonceStateID &&
		state.AllocationFence == prepared.AllocationFencingToken &&
		state.AllocationNonce == strconv.FormatUint(prepared.Nonce, 10) &&
		state.WithdrawalID == prepared.WithdrawalID &&
		state.PrincipalReservationID == prepared.PrincipalReservationID &&
		state.PrincipalReservationToken == prepared.PrincipalReservationToken &&
		state.PrincipalReservationAmount == prepared.PrincipalAmount &&
		state.FeeReservationID == prepared.FeeReservationID &&
		state.FeeReservationToken == prepared.FeeReservationToken &&
		state.FeeReservationAmount == prepared.MaximumFeeAmount &&
		state.AttemptFence == state.IntentFence &&
		state.AttemptFence == state.AllocationWorkerFence &&
		state.AttemptFence == state.WithdrawalFence &&
		state.AttemptFence == state.PrincipalReservationFence &&
		state.AttemptFence == state.FeeReservationFence &&
		state.AllocationOwner == state.AttemptWorker &&
		state.WithdrawalProjectID == state.IntentProjectID &&
		state.WithdrawalBlockchain == state.IntentBlockchainID &&
		state.WithdrawalAssetID == state.IntentAssetID
}

func (state broadcastTransitionState) readyForInitialTransition() bool {
	return state.AttemptReconciliationID == nil &&
		state.AttemptInitialContext &&
		state.AttemptProviderRef == nil &&
		state.AttemptSafeErrorCode == nil &&
		state.AttemptCompletedAt == nil &&
		state.AllocationStatus == "signed" &&
		state.AllocationSignedAt != nil &&
		state.AllocationBroadcastAt == nil &&
		state.WithdrawalStatus == "signing" &&
		state.WithdrawalLeaseOwner != nil &&
		*state.WithdrawalLeaseOwner == state.AttemptWorker &&
		state.WithdrawalTxHash == nil &&
		state.WithdrawalBroadcastAt == nil &&
		state.PrincipalReservationStatus == "active" &&
		state.FeeReservationStatus == "active"
}

func markBroadcastAttemptAccepted(
	tx *gorm.DB,
	prepared PreparedSignedAttempt,
	state broadcastTransitionState,
	now time.Time,
) error {
	result := tx.Exec(`
		UPDATE outbound_broadcast_attempts
		   SET status = 'accepted',
		       provider_reference = ?,
		       safe_context = ?::jsonb,
		       completed_at = ?,
		       updated_at = ?
		 WHERE id = ?
		   AND signed_transaction_intent_id = ?
		   AND withdrawal_id = ?
		   AND attempt_token = ?
		   AND status = 'started'
	`, state.IntentTxHash, broadcastAttemptAcceptedSafeContext, now, now,
		prepared.BroadcastAttemptID, prepared.SignedTransactionIntentID,
		prepared.WithdrawalID, prepared.BroadcastAttemptToken)
	return requireBroadcastTransitionRow(result, "accept EVM broadcast attempt")
}

func markBroadcastAllocationAccepted(
	tx *gorm.DB,
	prepared PreparedSignedAttempt,
	state broadcastTransitionState,
	now time.Time,
) error {
	result := tx.Exec(`
		UPDATE evm_nonce_allocations
		   SET status = 'broadcast', broadcast_at = ?, updated_at = ?
		 WHERE id = ?
		   AND nonce_state_id = ?
		   AND withdrawal_id = ?
		   AND allocation_fencing_token = ?
		   AND status = 'signed'
	`, now, now, prepared.NonceAllocationID, prepared.NonceStateID,
		prepared.WithdrawalID, state.AllocationFence)
	return requireBroadcastTransitionRow(result, "mark EVM nonce allocation broadcast")
}

func markWithdrawalBroadcast(
	tx *gorm.DB,
	prepared PreparedSignedAttempt,
	state broadcastTransitionState,
	now time.Time,
) error {
	result := tx.Exec(`
		UPDATE withdrawals
		   SET status = 'broadcast',
		       tx_hash = ?,
		       broadcast_at = ?,
		       lease_owner = NULL,
		       lease_acquired_at = NULL,
		       lease_expires_at = NULL,
		       updated_at = ?
		 WHERE id = ?
		   AND project_id = ?
		   AND blockchain_id = ?
		   AND status = 'signing'
		   AND lease_fencing_token = ?
	`, state.IntentTxHash, now, now, prepared.WithdrawalID,
		state.IntentProjectID, state.IntentBlockchainID, state.AttemptFence)
	return requireBroadcastTransitionRow(result, "mark EVM withdrawal broadcast")
}

func markBroadcastAttemptAmbiguous(
	tx *gorm.DB,
	prepared PreparedSignedAttempt,
	safeErrorCode string,
	now time.Time,
) error {
	result := tx.Exec(`
		UPDATE outbound_broadcast_attempts
		   SET status = 'ambiguous',
		       safe_error_code = ?,
		       safe_context = ?::jsonb,
		       completed_at = ?,
		       updated_at = ?
		 WHERE id = ?
		   AND signed_transaction_intent_id = ?
		   AND withdrawal_id = ?
		   AND attempt_token = ?
		   AND status = 'started'
	`, safeErrorCode, broadcastAttemptAmbiguousSafeContext, now, now,
		prepared.BroadcastAttemptID, prepared.SignedTransactionIntentID,
		prepared.WithdrawalID, prepared.BroadcastAttemptToken)
	return requireBroadcastTransitionRow(result, "mark EVM broadcast attempt ambiguous")
}

func markBroadcastAllocationAmbiguous(
	tx *gorm.DB,
	prepared PreparedSignedAttempt,
	state broadcastTransitionState,
	now time.Time,
) error {
	result := tx.Exec(`
		UPDATE evm_nonce_allocations
		   SET status = 'reconciliation_required', updated_at = ?
		 WHERE id = ?
		   AND nonce_state_id = ?
		   AND withdrawal_id = ?
		   AND allocation_fencing_token = ?
		   AND status = 'signed'
	`, now, prepared.NonceAllocationID, prepared.NonceStateID,
		prepared.WithdrawalID, state.AllocationFence)
	return requireBroadcastTransitionRow(result, "require EVM nonce reconciliation")
}

func markInitialBroadcastDeferred(
	tx *gorm.DB,
	prepared PreparedSignedAttempt,
	now time.Time,
) error {
	result := tx.Exec(`
		UPDATE outbound_broadcast_attempts
		   SET status = 'rejected', safe_error_code = ?, safe_context = ?::jsonb,
		       completed_at = ?, updated_at = ?
		 WHERE id = ?
		   AND signed_transaction_intent_id = ?
		   AND withdrawal_id = ?
		   AND attempt_token = ?
		   AND status = 'started'
	`, canonicalSendDeferredCode, broadcastAttemptDeferredSafeContext, now, now,
		prepared.BroadcastAttemptID, prepared.SignedTransactionIntentID,
		prepared.WithdrawalID, prepared.BroadcastAttemptToken)
	return requireBroadcastTransitionRow(result, "defer unauthorized EVM broadcast attempt")
}

func appendDeferredBroadcastReconciliationCase(
	tx *gorm.DB,
	prepared PreparedSignedAttempt,
	state broadcastTransitionState,
	delay time.Duration,
	now time.Time,
) error {
	caseID := deterministicBroadcastUUID("reconciliation", prepared.BroadcastAttemptID)
	result := tx.Exec(`
		INSERT INTO outbound_reconciliation_cases (
			id, project_id, blockchain_id, withdrawal_id,
			signed_transaction_intent_id, broadcast_attempt_id,
			generation, reason_code, status, attempt_count, max_attempts,
			next_attempt_at, lease_fencing_token,
			last_safe_error_code, last_error_at, safe_context,
			created_by, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, 1, 'canonical_admission_deferred',
		          'pending', 0, 20, CAST(? AS timestamptz) + (? * INTERVAL '1 microsecond'), 0,
		          ?, ?, ?::jsonb, ?, ?, ?)
	`, caseID, state.IntentProjectID, state.IntentBlockchainID,
		prepared.WithdrawalID, prepared.SignedTransactionIntentID,
		prepared.BroadcastAttemptID, now, delay.Microseconds(), canonicalSendDeferredCode,
		now, broadcastAttemptDeferredSafeContext, state.AttemptWorker, now, now)
	if result.Error != nil {
		return fmt.Errorf("append deferred EVM broadcast reconciliation case: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrBroadcastConflict
	}
	return nil
}

type withdrawalBroadcastPayload struct {
	WithdrawalID              string `json:"withdrawal_id"`
	NetworkID                 string `json:"network_id"`
	AssetID                   string `json:"asset_id"`
	TxHash                    string `json:"tx_hash"`
	Status                    string `json:"status"`
	BroadcastAttemptID        string `json:"broadcast_attempt_id"`
	SignedTransactionIntentID string `json:"signed_transaction_intent_id"`
}

func appendWithdrawalBroadcastEvent(
	tx *gorm.DB,
	prepared PreparedSignedAttempt,
	state broadcastTransitionState,
	now time.Time,
) error {
	payload, err := withdrawalBroadcastEventPayload(prepared, state)
	if err != nil {
		return err
	}
	key := withdrawalBroadcastEventKey(prepared.WithdrawalID)
	result := tx.Exec(`
		INSERT INTO outbox_events (
			id, project_id, deduplication_key, event_type, aggregate_type,
			aggregate_id, schema_version, payload, occurred_at, available_at, created_at
		) VALUES (?, ?, ?, 'withdrawal.broadcast', 'withdrawal', ?, 1,
		          ?::jsonb, ?, ?, ?)
	`, deterministicBroadcastUUID("event", prepared.BroadcastAttemptID),
		state.IntentProjectID, key, prepared.WithdrawalID.String(),
		string(payload), now, now, now)
	if result.Error != nil {
		return fmt.Errorf("append EVM withdrawal broadcast event: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrBroadcastConflict
	}
	return nil
}

func appendBroadcastReconciliationCase(
	tx *gorm.DB,
	prepared PreparedSignedAttempt,
	state broadcastTransitionState,
	safeErrorCode string,
	now time.Time,
) error {
	caseID := deterministicBroadcastUUID("reconciliation", prepared.BroadcastAttemptID)
	context, err := broadcastReconciliationContext(prepared, state)
	if err != nil {
		return errors.New("encode safe EVM reconciliation context")
	}
	result := tx.Exec(`
		INSERT INTO outbound_reconciliation_cases (
			id, project_id, blockchain_id, withdrawal_id,
			signed_transaction_intent_id, broadcast_attempt_id,
			generation, reason_code, status, attempt_count, max_attempts,
			next_attempt_at, lease_fencing_token,
			last_safe_error_code, last_error_at, safe_context,
			created_by, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, 1, 'ambiguous_broadcast', 'pending', 0, 20,
		          ?, 0, ?, ?, ?::jsonb, ?, ?, ?)
	`, caseID, state.IntentProjectID, state.IntentBlockchainID,
		prepared.WithdrawalID, prepared.SignedTransactionIntentID,
		prepared.BroadcastAttemptID, now, safeErrorCode, now,
		string(context), state.AttemptWorker, now, now)
	if result.Error != nil {
		return fmt.Errorf("append EVM broadcast reconciliation case: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrBroadcastConflict
	}
	return nil
}

func acceptedBroadcastReplay(
	tx *gorm.DB,
	prepared PreparedSignedAttempt,
	state broadcastTransitionState,
) error {
	if state.AttemptReconciliationID != nil || state.AttemptProviderRef == nil ||
		*state.AttemptProviderRef != state.IntentTxHash || state.AttemptSafeErrorCode != nil ||
		state.AttemptCompletedAt == nil ||
		!state.AttemptAcceptedContext ||
		state.AllocationStatus != "broadcast" || state.AllocationBroadcastAt == nil ||
		state.WithdrawalStatus != "broadcast" || state.WithdrawalLeaseOwner != nil ||
		state.WithdrawalTxHash == nil || *state.WithdrawalTxHash != state.IntentTxHash ||
		state.WithdrawalBroadcastAt == nil ||
		!state.AllocationBroadcastAt.Equal(*state.WithdrawalBroadcastAt) ||
		!state.AttemptCompletedAt.Equal(*state.WithdrawalBroadcastAt) ||
		state.PrincipalReservationStatus != "active" || state.FeeReservationStatus != "active" {
		return ErrBroadcastConflict
	}
	payload, err := withdrawalBroadcastEventPayload(prepared, state)
	if err != nil {
		return err
	}
	var exact bool
	query := tx.Raw(`
		SELECT EXISTS (
			SELECT 1
			  FROM outbox_events
			 WHERE id = ?
			   AND project_id = ?
			   AND deduplication_key = ?
			   AND event_type = 'withdrawal.broadcast'
			   AND aggregate_type = 'withdrawal'
			   AND aggregate_id = ?
			   AND schema_version = 1
			   AND payload = ?::jsonb
			   AND occurred_at = ?
			   AND available_at = ?
			   AND created_at = ?
		)
	`, deterministicBroadcastUUID("event", prepared.BroadcastAttemptID),
		state.IntentProjectID, withdrawalBroadcastEventKey(prepared.WithdrawalID),
		prepared.WithdrawalID.String(), string(payload), *state.WithdrawalBroadcastAt,
		*state.WithdrawalBroadcastAt, *state.WithdrawalBroadcastAt).Scan(&exact)
	if query.Error != nil {
		return fmt.Errorf("verify EVM withdrawal broadcast replay: %w", query.Error)
	}
	if !exact {
		return ErrBroadcastConflict
	}
	return nil
}

func ambiguousBroadcastReplay(
	tx *gorm.DB,
	prepared PreparedSignedAttempt,
	state broadcastTransitionState,
	safeErrorCode string,
) error {
	if state.AttemptReconciliationID != nil || state.AttemptProviderRef != nil ||
		state.AttemptSafeErrorCode == nil || *state.AttemptSafeErrorCode != safeErrorCode ||
		state.AttemptCompletedAt == nil ||
		!state.AttemptAmbiguousContext ||
		state.AllocationStatus != "reconciliation_required" || state.AllocationBroadcastAt != nil ||
		state.WithdrawalStatus != "signing" || state.WithdrawalTxHash != nil ||
		state.WithdrawalBroadcastAt != nil || state.PrincipalReservationStatus != "active" ||
		state.FeeReservationStatus != "active" {
		return ErrBroadcastConflict
	}

	caseID := deterministicBroadcastUUID("reconciliation", prepared.BroadcastAttemptID)
	context, err := broadcastReconciliationContext(prepared, state)
	if err != nil {
		return err
	}
	var exact bool
	query := tx.Raw(`
		SELECT EXISTS (
			SELECT 1
			  FROM outbound_reconciliation_cases
			 WHERE id = ?
			   AND project_id = ?
			   AND blockchain_id = ?
			   AND withdrawal_id = ?
			   AND signed_transaction_intent_id = ?
			   AND broadcast_attempt_id = ?
			   AND generation = 1
			   AND reason_code = 'ambiguous_broadcast'
			   AND status = 'pending'
			   AND attempt_count = 0
			   AND lease_fencing_token = 0
			   AND last_safe_error_code = ?
			   AND last_error_at = ?
			   AND next_attempt_at = ?
			   AND safe_context = ?::jsonb
			   AND created_by = ?
			   AND created_at = ?
		)
	`, caseID, state.IntentProjectID, state.IntentBlockchainID,
		prepared.WithdrawalID, prepared.SignedTransactionIntentID,
		prepared.BroadcastAttemptID, safeErrorCode, *state.AttemptCompletedAt,
		*state.AttemptCompletedAt, string(context), state.AttemptWorker,
		*state.AttemptCompletedAt).Scan(&exact)
	if query.Error != nil {
		return fmt.Errorf("verify EVM ambiguous broadcast replay: %w", query.Error)
	}
	if !exact {
		return ErrBroadcastConflict
	}
	return nil
}

func broadcastReconciliationContext(
	prepared PreparedSignedAttempt,
	state broadcastTransitionState,
) ([]byte, error) {
	context, err := json.Marshal(struct {
		BroadcastAttemptID        string `json:"broadcast_attempt_id"`
		SignedTransactionIntentID string `json:"signed_transaction_intent_id"`
		TxHash                    string `json:"tx_hash"`
		ExactSignedIntent         bool   `json:"exact_signed_intent"`
	}{
		BroadcastAttemptID:        prepared.BroadcastAttemptID.String(),
		SignedTransactionIntentID: prepared.SignedTransactionIntentID.String(),
		TxHash:                    state.IntentTxHash,
		ExactSignedIntent:         true,
	})
	if err != nil {
		return nil, errors.New("encode safe EVM reconciliation context")
	}
	return context, nil
}

func withdrawalBroadcastEventPayload(
	prepared PreparedSignedAttempt,
	state broadcastTransitionState,
) ([]byte, error) {
	payload, err := json.Marshal(withdrawalBroadcastPayload{
		WithdrawalID:              prepared.WithdrawalID.String(),
		NetworkID:                 state.IntentBlockchainID.String(),
		AssetID:                   state.IntentAssetID.String(),
		TxHash:                    state.IntentTxHash,
		Status:                    "broadcast",
		BroadcastAttemptID:        prepared.BroadcastAttemptID.String(),
		SignedTransactionIntentID: prepared.SignedTransactionIntentID.String(),
	})
	if err != nil {
		return nil, errors.New("encode safe EVM withdrawal broadcast event")
	}
	return payload, nil
}

func requireBroadcastTransitionRow(result *gorm.DB, operation string) error {
	if result.Error != nil {
		return fmt.Errorf("%s: %w", operation, result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrBroadcastConflict
	}
	return nil
}

func broadcastDatabaseTime(tx *gorm.DB) (time.Time, error) {
	var now time.Time
	if err := tx.Raw("SELECT clock_timestamp()").Scan(&now).Error; err != nil {
		return time.Time{}, fmt.Errorf("read EVM broadcast database time: %w", err)
	}
	return now.UTC(), nil
}

func deterministicBroadcastUUID(kind string, attemptID uuid.UUID) uuid.UUID {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("fiatless:evm:"+kind+":"+attemptID.String()))
}

func withdrawalBroadcastEventKey(withdrawalID uuid.UUID) string {
	return "withdrawal:" + withdrawalID.String() + ":withdrawal.broadcast"
}

func validPreparedBroadcast(prepared PreparedSignedAttempt) bool {
	return prepared.WithdrawalID != uuid.Nil &&
		prepared.PrincipalReservationID != uuid.Nil &&
		prepared.PrincipalReservationToken != uuid.Nil &&
		prepared.FeeReservationID != uuid.Nil &&
		prepared.FeeReservationToken != uuid.Nil &&
		prepared.NonceStateID != uuid.Nil &&
		prepared.NonceAllocationID != uuid.Nil &&
		prepared.AllocationFencingToken > 0 &&
		prepared.SignedTransactionIntentID != uuid.Nil &&
		prepared.BroadcastAttemptID != uuid.Nil &&
		prepared.BroadcastAttemptToken != uuid.Nil &&
		prepared.AttemptNumber > 0 &&
		providerIDPattern.MatchString(prepared.ProviderID) &&
		canonicalEVMTransactionHash(prepared.TxHash) &&
		!prepared.SignedAt.IsZero() &&
		!prepared.BroadcastStartedAt.IsZero()
}

func canonicalEVMTransactionHash(value string) bool {
	if len(value) != 66 || value[0] != '0' || value[1] != 'x' {
		return false
	}
	for i := 2; i < len(value); i++ {
		if (value[i] < '0' || value[i] > '9') && (value[i] < 'a' || value[i] > 'f') {
			return false
		}
	}
	return true
}
