package evmoutbound

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"fiatless/internal/ledger"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

const (
	reconciliationRebroadcastStartedContext   = `{"exact_persisted_bytes":true,"phase":"reconciliation_rebroadcast"}`
	reconciliationRebroadcastAcceptedContext  = `{"exact_persisted_bytes":true,"phase":"reconciliation_send_accepted"}`
	reconciliationRebroadcastAmbiguousContext = `{"exact_persisted_bytes":true,"phase":"reconciliation_send_outcome_ambiguous"}`
	reconciliationRebroadcastResolutionCode   = "exact_rebroadcast_accepted"
)

var (
	ErrInvalidReconciliationRebroadcast  = errors.New("invalid EVM reconciliation rebroadcast")
	ErrReconciliationRebroadcastConflict = errors.New("EVM reconciliation rebroadcast conflicts with persisted state")
)

// PreparedReconciliationRebroadcast is the exact immutable wire transaction
// plus the durable attempt that owns one network send. Only SendRequired=true
// authorizes a caller to send; idempotent replays return false.
type PreparedReconciliationRebroadcast struct {
	CaseID                    uuid.UUID
	ProjectID                 uuid.UUID
	BlockchainID              uuid.UUID
	WithdrawalID              uuid.UUID
	SignedTransactionIntentID uuid.UUID
	NonceAllocationID         uuid.UUID
	BroadcastAttemptID        uuid.UUID
	BroadcastAttemptToken     uuid.UUID

	ReconciliationFencingToken int64
	WithdrawalFencingToken     int64
	ClaimedAttemptCount        int
	AttemptNumber              int

	Owner        string
	ProviderID   string
	TxHash       string
	StartedAt    time.Time
	SendRequired bool

	signedTransactionBytes []byte

	PrincipalReservationID    uuid.UUID
	PrincipalReservationToken uuid.UUID
	PrincipalAmount           string
	FeeReservationID          uuid.UUID
	FeeReservationToken       uuid.UUID
	MaximumFeeAmount          string
}

func (prepared PreparedReconciliationRebroadcast) SignedTransactionBytes() []byte {
	return bytes.Clone(prepared.signedTransactionBytes)
}

func (prepared PreparedReconciliationRebroadcast) String() string {
	return fmt.Sprintf(
		"PreparedReconciliationRebroadcast{case=%s intent=%s attempt=%s token=%s tx_hash=%s provider=%s owner=%s reconciliation_fence=%d withdrawal_fence=%d attempt_number=%d started_at=%s send_required=%t signed_bytes=[REDACTED]}",
		prepared.CaseID, prepared.SignedTransactionIntentID, prepared.BroadcastAttemptID,
		prepared.BroadcastAttemptToken, prepared.TxHash, prepared.ProviderID, prepared.Owner,
		prepared.ReconciliationFencingToken, prepared.WithdrawalFencingToken,
		prepared.AttemptNumber, prepared.StartedAt.Format(time.RFC3339Nano), prepared.SendRequired,
	)
}

func (prepared PreparedReconciliationRebroadcast) GoString() string { return prepared.String() }

type reconciliationRebroadcastCaseRow struct {
	CaseID                    uuid.UUID  `gorm:"column:case_id"`
	ProjectID                 uuid.UUID  `gorm:"column:project_id"`
	BlockchainID              uuid.UUID  `gorm:"column:blockchain_id"`
	WithdrawalID              uuid.UUID  `gorm:"column:withdrawal_id"`
	SignedTransactionIntentID uuid.UUID  `gorm:"column:signed_transaction_intent_id"`
	Status                    string     `gorm:"column:status"`
	AttemptCount              int        `gorm:"column:attempt_count"`
	MaxAttempts               int        `gorm:"column:max_attempts"`
	Owner                     *string    `gorm:"column:lease_owner"`
	Fence                     int64      `gorm:"column:lease_fencing_token"`
	Live                      bool       `gorm:"column:lease_live"`
	NextAttemptAt             *time.Time `gorm:"column:next_attempt_at"`
	LastSafeErrorCode         *string    `gorm:"column:last_safe_error_code"`
	LastErrorAt               *time.Time `gorm:"column:last_error_at"`
	AttentionReasonCode       *string    `gorm:"column:attention_reason_code"`
	AttentionRequestedAt      *time.Time `gorm:"column:attention_requested_at"`
	ResolutionCode            *string    `gorm:"column:resolution_code"`
	ResolutionActorID         *string    `gorm:"column:resolution_actor_id"`
	ResolvedAt                *time.Time `gorm:"column:resolved_at"`
}

type reconciliationRebroadcastAttemptRow struct {
	AttemptID                  uuid.UUID  `gorm:"column:attempt_id"`
	SignedTransactionIntentID  uuid.UUID  `gorm:"column:signed_transaction_intent_id"`
	WithdrawalID               uuid.UUID  `gorm:"column:withdrawal_id"`
	BlockchainID               uuid.UUID  `gorm:"column:blockchain_id"`
	AttemptNumber              int        `gorm:"column:attempt_number"`
	AttemptToken               uuid.UUID  `gorm:"column:attempt_token"`
	WithdrawalFencingToken     int64      `gorm:"column:withdrawal_fencing_token"`
	ReconciliationCaseID       *uuid.UUID `gorm:"column:reconciliation_case_id"`
	ReconciliationFencingToken *int64     `gorm:"column:reconciliation_fencing_token"`
	ProviderID                 string     `gorm:"column:provider"`
	WorkerID                   string     `gorm:"column:worker_id"`
	Status                     string     `gorm:"column:status"`
	ProviderReference          *string    `gorm:"column:provider_reference"`
	SafeErrorCode              *string    `gorm:"column:safe_error_code"`
	StartedContext             bool       `gorm:"column:started_context"`
	AcceptedContext            bool       `gorm:"column:accepted_context"`
	AmbiguousContext           bool       `gorm:"column:ambiguous_context"`
	DeferredContext            bool       `gorm:"column:deferred_context"`
	StartedAt                  time.Time  `gorm:"column:started_at"`
	CompletedAt                *time.Time `gorm:"column:completed_at"`
}

type reconciliationRebroadcastLifecycleRow struct {
	ChainAssetID uuid.UUID `gorm:"column:chain_asset_id"`

	NonceAllocationID uuid.UUID  `gorm:"column:nonce_allocation_id"`
	NonceStatus       string     `gorm:"column:nonce_status"`
	NonceBroadcastAt  *time.Time `gorm:"column:nonce_broadcast_at"`
	NonceFence        int64      `gorm:"column:nonce_withdrawal_fence"`

	WithdrawalProjectID  uuid.UUID  `gorm:"column:withdrawal_project_id"`
	WithdrawalBlockchain uuid.UUID  `gorm:"column:withdrawal_blockchain_id"`
	WithdrawalAssetID    uuid.UUID  `gorm:"column:withdrawal_asset_id"`
	WithdrawalStatus     string     `gorm:"column:withdrawal_status"`
	WithdrawalFence      int64      `gorm:"column:withdrawal_fence"`
	WithdrawalLeaseOwner *string    `gorm:"column:withdrawal_lease_owner"`
	WithdrawalLeaseStart *time.Time `gorm:"column:withdrawal_lease_acquired_at"`
	WithdrawalLeaseEnd   *time.Time `gorm:"column:withdrawal_lease_expires_at"`
	WithdrawalTxHash     *string    `gorm:"column:withdrawal_tx_hash"`
	WithdrawalBroadcast  *time.Time `gorm:"column:withdrawal_broadcast_at"`
}

type reconciliationRebroadcastHoldRow struct {
	ID               uuid.UUID `gorm:"column:id"`
	ReservationToken uuid.UUID `gorm:"column:reservation_token"`
	AccountID        uuid.UUID `gorm:"column:project_asset_account_id"`
	ChainAssetID     uuid.UUID `gorm:"column:chain_asset_id"`
	Purpose          string    `gorm:"column:purpose"`
	Amount           string    `gorm:"column:amount"`
	Status           string    `gorm:"column:status"`
	Fence            int64     `gorm:"column:withdrawal_fencing_token"`
	ProjectID        uuid.UUID `gorm:"column:project_id"`
	Blockchain       uuid.UUID `gorm:"column:blockchain_id"`
}

// PrepareReconciliationRebroadcast persists a reconciliation-owned STARTED
// attempt before returning the exact bytes. The case row lock makes one caller
// the sender; concurrent/idempotent callers receive SendRequired=false.
func (s *Store) PrepareReconciliationRebroadcast(
	ctx context.Context,
	lease ReconciliationLease,
) (PreparedReconciliationRebroadcast, error) {
	if !validReconciliationLeaseToken(lease) {
		return PreparedReconciliationRebroadcast{}, ErrInvalidReconciliationRebroadcast
	}

	var prepared PreparedReconciliationRebroadcast
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		caseRow, found, err := lockReconciliationRebroadcastCase(tx, lease.CaseID)
		if err != nil {
			return err
		}
		if !found || !liveReconciliationRebroadcastLease(caseRow, lease) {
			return ErrReconciliationLeaseLost
		}

		evidence, found, err := loadReconciliationEvidence(tx, caseRow.CaseID)
		if err != nil {
			return err
		}
		if !found || !validReconciliationEvidence(evidence) ||
			!reconciliationRebroadcastCaseMatchesEvidence(caseRow, evidence) {
			return ErrReconciliationRebroadcastConflict
		}
		lifecycle, found, err := lockReconciliationRebroadcastLifecycle(tx, evidence)
		if err != nil {
			return err
		}
		if !found || !validReconciliationRebroadcastLifecycle(lifecycle, caseRow, evidence) {
			return ErrReconciliationRebroadcastConflict
		}
		holds, err := lockReconciliationRebroadcastHolds(tx, caseRow, evidence)
		if err != nil {
			return err
		}
		if !validReconciliationRebroadcastHolds(holds, caseRow, evidence) {
			return ErrReconciliationRebroadcastConflict
		}

		existing, err := lockReconciliationRebroadcastAttempts(
			tx, caseRow.CaseID, caseRow.Fence,
		)
		if err != nil {
			return err
		}
		if len(existing) > 1 {
			return ErrReconciliationRebroadcastConflict
		}
		if len(existing) == 1 {
			if !validStartedReconciliationRebroadcast(existing[0], caseRow, evidence) {
				return ErrReconciliationRebroadcastConflict
			}
			prepared = preparedReconciliationRebroadcast(caseRow, evidence, lifecycle, holds, existing[0], false)
			return nil
		}

		attemptNumber, err := nextReconciliationRebroadcastAttemptNumber(
			tx, caseRow.SignedTransactionIntentID,
		)
		if err != nil {
			return err
		}
		startedAt, err := broadcastDatabaseTime(tx)
		if err != nil {
			return err
		}
		attempt := reconciliationRebroadcastAttemptRow{
			AttemptID:              deterministicReconciliationRebroadcastUUID("attempt", caseRow.CaseID, caseRow.Fence),
			AttemptToken:           deterministicReconciliationRebroadcastUUID("token", caseRow.CaseID, caseRow.Fence),
			AttemptNumber:          attemptNumber,
			ProviderID:             *evidence.ProviderID,
			WorkerID:               lease.Owner,
			StartedAt:              startedAt,
			WithdrawalFencingToken: evidence.WithdrawalFencingToken,
		}
		if err := insertReconciliationRebroadcastAttempt(tx, caseRow, evidence, attempt); err != nil {
			return err
		}
		attempt.SignedTransactionIntentID = caseRow.SignedTransactionIntentID
		attempt.WithdrawalID = caseRow.WithdrawalID
		attempt.BlockchainID = caseRow.BlockchainID
		attempt.ReconciliationCaseID = &caseRow.CaseID
		attempt.ReconciliationFencingToken = &caseRow.Fence
		attempt.Status = "started"
		attempt.StartedContext = true
		prepared = preparedReconciliationRebroadcast(caseRow, evidence, lifecycle, holds, attempt, true)
		return nil
	})
	if err != nil {
		return PreparedReconciliationRebroadcast{}, normalizeReconciliationRebroadcastError(err)
	}
	return prepared, nil
}

// AcceptReconciliationRebroadcast commits an acknowledgement only when the
// provider names the hash derived from the exact immutable signed bytes.
func (s *Store) AcceptReconciliationRebroadcast(
	ctx context.Context,
	prepared PreparedReconciliationRebroadcast,
	providerTxHash string,
) error {
	if !validPreparedReconciliationRebroadcast(prepared) ||
		!canonicalEVMTransactionHash(providerTxHash) {
		return ErrInvalidReconciliationRebroadcast
	}

	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		state, err := lockReconciliationRebroadcastTransition(tx, prepared)
		if err != nil {
			return err
		}
		if providerTxHash != state.evidence.TxHash || prepared.TxHash != state.evidence.TxHash {
			return ErrReconciliationRebroadcastConflict
		}

		switch state.attempt.Status {
		case "accepted":
			return verifyAcceptedReconciliationRebroadcastReplay(tx, prepared, state)
		case "started":
			if !livePreparedReconciliationRebroadcastLease(state.caseRow, prepared) {
				return ErrReconciliationLeaseLost
			}
			if !readyReconciliationRebroadcastTransition(state) {
				return ErrReconciliationRebroadcastConflict
			}
		default:
			return ErrReconciliationRebroadcastConflict
		}

		now, err := broadcastDatabaseTime(tx)
		if err != nil {
			return err
		}
		if err := acceptReconciliationRebroadcastAttempt(tx, prepared, state, now); err != nil {
			return err
		}
		if err := broadcastReconciliationNonce(tx, prepared, state, now); err != nil {
			return err
		}
		if err := broadcastReconciliationWithdrawal(tx, prepared, state, now); err != nil {
			return err
		}
		if err := resolveAcceptedReconciliationCase(tx, prepared, now); err != nil {
			return err
		}
		return appendReconciliationWithdrawalBroadcastEvent(tx, prepared, state, now)
	})
	return normalizeReconciliationRebroadcastError(err)
}

// MarkReconciliationRebroadcastAmbiguous preserves all money and nonce
// evidence while scheduling a fenced retry or escalating the exhausted case.
func (s *Store) MarkReconciliationRebroadcastAmbiguous(
	ctx context.Context,
	prepared PreparedReconciliationRebroadcast,
	delay time.Duration,
	safeErrorCode string,
) error {
	if !validPreparedReconciliationRebroadcast(prepared) || delay < 0 ||
		(delay > 0 && delay.Microseconds() == 0) || delay > maxReconciliationRetryDelay ||
		!validSafeCode(safeErrorCode) {
		return ErrInvalidReconciliationRebroadcast
	}

	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		state, err := lockReconciliationRebroadcastTransition(tx, prepared)
		if err != nil {
			return err
		}
		switch state.attempt.Status {
		case "ambiguous":
			return verifyAmbiguousReconciliationRebroadcastReplay(state, delay, safeErrorCode)
		case "started":
			if !livePreparedReconciliationRebroadcastLease(state.caseRow, prepared) {
				return ErrReconciliationLeaseLost
			}
			if !readyReconciliationRebroadcastTransition(state) {
				return ErrReconciliationRebroadcastConflict
			}
		default:
			return ErrReconciliationRebroadcastConflict
		}

		now, err := broadcastDatabaseTime(tx)
		if err != nil {
			return err
		}
		if err := markReconciliationRebroadcastAttemptAmbiguous(
			tx, prepared, safeErrorCode, now,
		); err != nil {
			return err
		}
		return finishAmbiguousReconciliationCase(tx, prepared, state.caseRow, delay, safeErrorCode, now)
	})
	return normalizeReconciliationRebroadcastError(err)
}

// DeferReconciliationRebroadcast records that final database authorization
// prevented the network call. It returns the case to retry without consuming
// the bounded reconciliation attempt budget.
func (s *Store) DeferReconciliationRebroadcast(
	ctx context.Context,
	prepared PreparedReconciliationRebroadcast,
	delay time.Duration,
) error {
	if !validPreparedReconciliationRebroadcast(prepared) || delay < 0 ||
		(delay > 0 && delay.Microseconds() == 0) || delay > maxReconciliationRetryDelay {
		return ErrInvalidReconciliationRebroadcast
	}
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		state, err := lockReconciliationRebroadcastTransition(tx, prepared)
		if err != nil {
			return err
		}
		switch state.attempt.Status {
		case "rejected":
			if state.attempt.DeferredContext && state.attempt.SafeErrorCode != nil &&
				*state.attempt.SafeErrorCode == canonicalSendDeferredCode &&
				state.attempt.CompletedAt != nil && state.caseRow.Status == "retry" &&
				state.caseRow.Owner == nil && state.caseRow.NextAttemptAt != nil &&
				state.caseRow.AttemptCount == prepared.ClaimedAttemptCount-1 &&
				state.caseRow.LastSafeErrorCode != nil &&
				*state.caseRow.LastSafeErrorCode == canonicalSendDeferredCode &&
				state.caseRow.LastErrorAt != nil &&
				state.caseRow.LastErrorAt.Equal(*state.attempt.CompletedAt) &&
				state.caseRow.NextAttemptAt.Equal(state.attempt.CompletedAt.Add(delay)) {
				return nil
			}
			return ErrReconciliationRebroadcastConflict
		case "started":
			if !livePreparedReconciliationRebroadcastLease(state.caseRow, prepared) {
				return ErrReconciliationLeaseLost
			}
			if !readyReconciliationRebroadcastTransition(state) {
				return ErrReconciliationRebroadcastConflict
			}
			if state.caseRow.AttemptCount != prepared.ClaimedAttemptCount {
				return ErrReconciliationRebroadcastConflict
			}
		default:
			return ErrReconciliationRebroadcastConflict
		}

		now, err := broadcastDatabaseTime(tx)
		if err != nil {
			return err
		}
		result := tx.Exec(`
			UPDATE outbound_broadcast_attempts
			   SET status = 'rejected', safe_error_code = ?, safe_context = ?::jsonb,
			       completed_at = ?, updated_at = ?
			 WHERE id = ? AND attempt_token = ?
			   AND signed_transaction_intent_id = ?
			   AND reconciliation_case_id = ?
			   AND reconciliation_fencing_token = ?
			   AND status = 'started'
		`, canonicalSendDeferredCode, broadcastAttemptDeferredSafeContext, now, now,
			prepared.BroadcastAttemptID, prepared.BroadcastAttemptToken,
			prepared.SignedTransactionIntentID, prepared.CaseID,
			prepared.ReconciliationFencingToken)
		if err := requireReconciliationRebroadcastRow(
			result, "defer unauthorized EVM reconciliation send", true,
		); err != nil {
			return err
		}
		result = tx.Exec(`
			UPDATE outbound_reconciliation_cases
			   SET status = 'retry',
			       attempt_count = GREATEST(attempt_count - 1, 0),
			       next_attempt_at = CAST(? AS timestamptz) + (? * INTERVAL '1 microsecond'),
			       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
			       last_safe_error_code = ?, last_error_at = ?, updated_at = ?
			 WHERE id = ?
			   AND status = 'running'
			   AND lease_owner = ?
			   AND lease_fencing_token = ?
			   AND lease_expires_at > clock_timestamp()
		`, now, delay.Microseconds(), canonicalSendDeferredCode, now, now,
			prepared.CaseID, prepared.Owner, prepared.ReconciliationFencingToken)
		return requireReconciliationRebroadcastRow(
			result, "defer canonical EVM reconciliation case", true,
		)
	})
	return normalizeReconciliationRebroadcastError(err)
}

type reconciliationRebroadcastTransition struct {
	caseRow   reconciliationRebroadcastCaseRow
	attempt   reconciliationRebroadcastAttemptRow
	evidence  reconciliationEvidenceRow
	lifecycle reconciliationRebroadcastLifecycleRow
	holds     []reconciliationRebroadcastHoldRow
}

func lockReconciliationRebroadcastTransition(
	tx *gorm.DB,
	prepared PreparedReconciliationRebroadcast,
) (reconciliationRebroadcastTransition, error) {
	caseRow, found, err := lockReconciliationRebroadcastCase(tx, prepared.CaseID)
	if err != nil {
		return reconciliationRebroadcastTransition{}, err
	}
	if !found {
		return reconciliationRebroadcastTransition{}, ErrReconciliationRebroadcastConflict
	}
	attempt, found, err := lockReconciliationRebroadcastAttempt(tx, prepared)
	if err != nil {
		return reconciliationRebroadcastTransition{}, err
	}
	if !found {
		return reconciliationRebroadcastTransition{}, ErrReconciliationRebroadcastConflict
	}
	evidence, found, err := loadReconciliationEvidence(tx, caseRow.CaseID)
	if err != nil {
		return reconciliationRebroadcastTransition{}, err
	}
	if !found || !validReconciliationEvidence(evidence) ||
		!reconciliationRebroadcastCaseMatchesEvidence(caseRow, evidence) ||
		!reconciliationRebroadcastAttemptMatchesPrepared(attempt, prepared, caseRow, evidence) {
		return reconciliationRebroadcastTransition{}, ErrReconciliationRebroadcastConflict
	}
	lifecycle, found, err := lockReconciliationRebroadcastLifecycle(tx, evidence)
	if err != nil {
		return reconciliationRebroadcastTransition{}, err
	}
	if !found || !validReconciliationRebroadcastLifecycle(lifecycle, caseRow, evidence) {
		return reconciliationRebroadcastTransition{}, ErrReconciliationRebroadcastConflict
	}
	holds, err := lockReconciliationRebroadcastHolds(tx, caseRow, evidence)
	if err != nil {
		return reconciliationRebroadcastTransition{}, err
	}
	if !validReconciliationRebroadcastHolds(holds, caseRow, evidence) ||
		!preparedReconciliationHoldsMatch(prepared, holds) ||
		prepared.NonceAllocationID != lifecycle.NonceAllocationID {
		return reconciliationRebroadcastTransition{}, ErrReconciliationRebroadcastConflict
	}
	return reconciliationRebroadcastTransition{
		caseRow: caseRow, attempt: attempt, evidence: evidence,
		lifecycle: lifecycle, holds: holds,
	}, nil
}

func lockReconciliationRebroadcastCase(
	tx *gorm.DB,
	caseID uuid.UUID,
) (reconciliationRebroadcastCaseRow, bool, error) {
	var row reconciliationRebroadcastCaseRow
	result := tx.Raw(`
		SELECT id AS case_id, project_id, blockchain_id, withdrawal_id,
		       signed_transaction_intent_id, status, attempt_count, max_attempts,
		       lease_owner, lease_fencing_token,
		       COALESCE(lease_expires_at > clock_timestamp(), false) AS lease_live,
		       next_attempt_at, last_safe_error_code, last_error_at,
		       attention_reason_code, attention_requested_at,
		       resolution_code, resolution_actor_id, resolved_at
		  FROM outbound_reconciliation_cases
		 WHERE id = ?
		 FOR UPDATE
	`, caseID).Scan(&row)
	if result.Error != nil {
		return reconciliationRebroadcastCaseRow{}, false,
			fmt.Errorf("lock EVM reconciliation rebroadcast case: %w", result.Error)
	}
	return row, result.RowsAffected == 1 && row.CaseID != uuid.Nil, nil
}

func lockReconciliationRebroadcastAttempts(
	tx *gorm.DB,
	caseID uuid.UUID,
	fence int64,
) ([]reconciliationRebroadcastAttemptRow, error) {
	var rows []reconciliationRebroadcastAttemptRow
	result := tx.Raw(reconciliationRebroadcastAttemptSelect+`
		 WHERE attempt.reconciliation_case_id = ?
		   AND attempt.reconciliation_fencing_token = ?
		 ORDER BY attempt.attempt_number, attempt.id
		 FOR UPDATE
	`, caseID, fence).Scan(&rows)
	if result.Error != nil {
		return nil, fmt.Errorf("lock EVM reconciliation rebroadcast attempts: %w", result.Error)
	}
	return rows, nil
}

func lockReconciliationRebroadcastAttempt(
	tx *gorm.DB,
	prepared PreparedReconciliationRebroadcast,
) (reconciliationRebroadcastAttemptRow, bool, error) {
	var row reconciliationRebroadcastAttemptRow
	result := tx.Raw(reconciliationRebroadcastAttemptSelect+`
		 WHERE attempt.id = ?
		   AND attempt.attempt_token = ?
		   AND attempt.reconciliation_case_id = ?
		   AND attempt.reconciliation_fencing_token = ?
		 FOR UPDATE
	`, prepared.BroadcastAttemptID, prepared.BroadcastAttemptToken,
		prepared.CaseID, prepared.ReconciliationFencingToken).Scan(&row)
	if result.Error != nil {
		return reconciliationRebroadcastAttemptRow{}, false,
			fmt.Errorf("lock EVM reconciliation rebroadcast attempt: %w", result.Error)
	}
	return row, result.RowsAffected == 1 && row.AttemptID != uuid.Nil, nil
}

const reconciliationRebroadcastAttemptSelect = `
		SELECT attempt.id AS attempt_id,
		       attempt.signed_transaction_intent_id,
		       attempt.withdrawal_id,
		       attempt.blockchain_id,
		       attempt.attempt_number,
		       attempt.attempt_token,
		       attempt.withdrawal_fencing_token,
		       attempt.reconciliation_case_id,
		       attempt.reconciliation_fencing_token,
		       attempt.provider,
		       attempt.worker_id,
		       attempt.status,
		       attempt.provider_reference,
		       attempt.safe_error_code,
		       attempt.safe_context = '` + reconciliationRebroadcastStartedContext + `'::jsonb AS started_context,
		       attempt.safe_context = '` + reconciliationRebroadcastAcceptedContext + `'::jsonb AS accepted_context,
		       attempt.safe_context = '` + reconciliationRebroadcastAmbiguousContext + `'::jsonb AS ambiguous_context,
		       attempt.safe_context = '` + broadcastAttemptDeferredSafeContext + `'::jsonb AS deferred_context,
		       attempt.started_at,
		       attempt.completed_at
		  FROM outbound_broadcast_attempts AS attempt`

func lockReconciliationRebroadcastLifecycle(
	tx *gorm.DB,
	evidence reconciliationEvidenceRow,
) (reconciliationRebroadcastLifecycleRow, bool, error) {
	var row reconciliationRebroadcastLifecycleRow
	result := tx.Raw(`
		SELECT intent.chain_asset_id,
		       allocation.id AS nonce_allocation_id,
		       allocation.status AS nonce_status,
		       allocation.broadcast_at AS nonce_broadcast_at,
		       allocation.withdrawal_fencing_token AS nonce_withdrawal_fence,
		       withdrawal.project_id AS withdrawal_project_id,
		       withdrawal.blockchain_id AS withdrawal_blockchain_id,
		       withdrawal.chain_asset_id AS withdrawal_asset_id,
		       withdrawal.status AS withdrawal_status,
		       withdrawal.lease_fencing_token AS withdrawal_fence,
		       withdrawal.lease_owner AS withdrawal_lease_owner,
		       withdrawal.lease_acquired_at AS withdrawal_lease_acquired_at,
		       withdrawal.lease_expires_at AS withdrawal_lease_expires_at,
		       withdrawal.tx_hash AS withdrawal_tx_hash,
		       withdrawal.broadcast_at AS withdrawal_broadcast_at
		  FROM signed_transaction_intents AS intent
		  JOIN evm_nonce_allocations AS allocation
		    ON allocation.id = intent.evm_nonce_allocation_id
		   AND allocation.withdrawal_id = intent.withdrawal_id
		   AND allocation.blockchain_id = intent.blockchain_id
		  JOIN withdrawals AS withdrawal
		    ON withdrawal.id = intent.withdrawal_id
		   AND withdrawal.project_id = intent.project_id
		   AND withdrawal.blockchain_id = intent.blockchain_id
		   AND withdrawal.chain_asset_id = intent.chain_asset_id
		 WHERE intent.id = ?
		   AND intent.withdrawal_id = ?
		   AND intent.blockchain_id = ?
		 FOR UPDATE OF allocation, withdrawal
	`, evidence.SignedTransactionIntentID, evidence.WithdrawalID,
		evidence.BlockchainID).Scan(&row)
	if result.Error != nil {
		return reconciliationRebroadcastLifecycleRow{}, false,
			fmt.Errorf("lock EVM reconciliation rebroadcast lifecycle: %w", result.Error)
	}
	return row, result.RowsAffected == 1 && row.NonceAllocationID != uuid.Nil, nil
}

func lockReconciliationRebroadcastHolds(
	tx *gorm.DB,
	caseRow reconciliationRebroadcastCaseRow,
	evidence reconciliationEvidenceRow,
) ([]reconciliationRebroadcastHoldRow, error) {
	var rows []reconciliationRebroadcastHoldRow
	result := tx.Raw(`
		SELECT id, reservation_token, project_asset_account_id, chain_asset_id,
		       purpose, amount::text AS amount, status, withdrawal_fencing_token,
		       project_id, blockchain_id
		  FROM withdrawal_reservations
		 WHERE withdrawal_id = ?
		   AND withdrawal_fencing_token = ?
		   AND purpose IN ('principal', 'network_fee')
		 ORDER BY purpose, id
		 FOR UPDATE
	`, caseRow.WithdrawalID, evidence.WithdrawalFencingToken).Scan(&rows)
	if result.Error != nil {
		return nil, fmt.Errorf("lock EVM reconciliation rebroadcast holds: %w", result.Error)
	}
	return rows, nil
}

func nextReconciliationRebroadcastAttemptNumber(
	tx *gorm.DB,
	intentID uuid.UUID,
) (int, error) {
	var attemptNumber int
	if err := tx.Raw(`
		SELECT COALESCE(MAX(attempt_number), 0) + 1
		  FROM outbound_broadcast_attempts
		 WHERE signed_transaction_intent_id = ?
	`, intentID).Scan(&attemptNumber).Error; err != nil {
		return 0, fmt.Errorf("allocate EVM reconciliation rebroadcast number: %w", err)
	}
	if attemptNumber <= 1 {
		return 0, ErrReconciliationRebroadcastConflict
	}
	return attemptNumber, nil
}

func insertReconciliationRebroadcastAttempt(
	tx *gorm.DB,
	caseRow reconciliationRebroadcastCaseRow,
	evidence reconciliationEvidenceRow,
	attempt reconciliationRebroadcastAttemptRow,
) error {
	result := tx.Exec(`
		INSERT INTO outbound_broadcast_attempts (
			id, signed_transaction_intent_id, withdrawal_id, blockchain_id,
			attempt_number, attempt_token, withdrawal_fencing_token,
			reconciliation_case_id, reconciliation_fencing_token,
			provider, worker_id, status, safe_context,
			started_at, created_at, updated_at
		)
		SELECT ?, reconciliation.signed_transaction_intent_id,
		       reconciliation.withdrawal_id, reconciliation.blockchain_id,
		       ?, ?, ?, reconciliation.id, reconciliation.lease_fencing_token,
		       ?, reconciliation.lease_owner, 'started', ?::jsonb, ?, ?, ?
		  FROM outbound_reconciliation_cases AS reconciliation
		 WHERE reconciliation.id = ?
		   AND reconciliation.status = 'running'
		   AND reconciliation.lease_owner = ?
		   AND reconciliation.lease_fencing_token = ?
		   AND reconciliation.lease_expires_at > clock_timestamp()
	`, attempt.AttemptID, attempt.AttemptNumber, attempt.AttemptToken,
		evidence.WithdrawalFencingToken, attempt.ProviderID,
		reconciliationRebroadcastStartedContext, attempt.StartedAt,
		attempt.StartedAt, attempt.StartedAt, caseRow.CaseID,
		attempt.WorkerID, caseRow.Fence)
	if result.Error != nil {
		return fmt.Errorf("persist EVM reconciliation rebroadcast attempt: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrReconciliationLeaseLost
	}
	return nil
}

func acceptReconciliationRebroadcastAttempt(
	tx *gorm.DB,
	prepared PreparedReconciliationRebroadcast,
	state reconciliationRebroadcastTransition,
	now time.Time,
) error {
	result := tx.Exec(`
		UPDATE outbound_broadcast_attempts AS attempt
		   SET status = 'accepted', provider_reference = ?, safe_context = ?::jsonb,
		       completed_at = ?, updated_at = ?
		 WHERE attempt.id = ?
		   AND attempt.attempt_token = ?
		   AND attempt.signed_transaction_intent_id = ?
		   AND attempt.reconciliation_case_id = ?
		   AND attempt.reconciliation_fencing_token = ?
		   AND attempt.status = 'started'
		   AND EXISTS (
		       SELECT 1 FROM outbound_reconciliation_cases AS reconciliation
		        WHERE reconciliation.id = attempt.reconciliation_case_id
		          AND reconciliation.status = 'running'
		          AND reconciliation.lease_owner = attempt.worker_id
		          AND reconciliation.lease_fencing_token = attempt.reconciliation_fencing_token
		          AND reconciliation.lease_expires_at > clock_timestamp()
		   )
	`, state.evidence.TxHash, reconciliationRebroadcastAcceptedContext,
		now, now, prepared.BroadcastAttemptID, prepared.BroadcastAttemptToken,
		prepared.SignedTransactionIntentID, prepared.CaseID,
		prepared.ReconciliationFencingToken)
	return requireReconciliationRebroadcastRow(result, "accept EVM reconciliation rebroadcast", true)
}

func broadcastReconciliationNonce(
	tx *gorm.DB,
	prepared PreparedReconciliationRebroadcast,
	state reconciliationRebroadcastTransition,
	now time.Time,
) error {
	result := tx.Exec(`
		UPDATE evm_nonce_allocations
		   SET status = 'broadcast', broadcast_at = COALESCE(broadcast_at, ?), updated_at = ?
		 WHERE id = ?
		   AND withdrawal_id = ?
		   AND blockchain_id = ?
		   AND withdrawal_fencing_token = ?
		   AND status = 'reconciliation_required'
	`, now, now, state.lifecycle.NonceAllocationID, prepared.WithdrawalID,
		prepared.BlockchainID, prepared.WithdrawalFencingToken)
	return requireReconciliationRebroadcastRow(result, "mark reconciled EVM nonce broadcast", false)
}

func broadcastReconciliationWithdrawal(
	tx *gorm.DB,
	prepared PreparedReconciliationRebroadcast,
	state reconciliationRebroadcastTransition,
	now time.Time,
) error {
	result := tx.Exec(`
		UPDATE withdrawals
		   SET status = 'broadcast', tx_hash = ?, broadcast_at = ?,
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       updated_at = ?
		 WHERE id = ?
		   AND project_id = ?
		   AND blockchain_id = ?
		   AND chain_asset_id = ?
		   AND status = 'signing'
		   AND lease_fencing_token = ?
		   AND tx_hash IS NULL
		   AND broadcast_at IS NULL
	`, state.evidence.TxHash, now, now, prepared.WithdrawalID,
		prepared.ProjectID, prepared.BlockchainID, state.lifecycle.ChainAssetID,
		prepared.WithdrawalFencingToken)
	return requireReconciliationRebroadcastRow(result, "mark reconciled EVM withdrawal broadcast", false)
}

func resolveAcceptedReconciliationCase(
	tx *gorm.DB,
	prepared PreparedReconciliationRebroadcast,
	now time.Time,
) error {
	result := tx.Exec(`
		UPDATE outbound_reconciliation_cases
		   SET status = 'resolved', next_attempt_at = NULL,
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       resolution_code = ?, resolution_actor_id = ?, resolved_at = ?, updated_at = ?
		 WHERE id = ?
		   AND status = 'running'
		   AND lease_owner = ?
		   AND lease_fencing_token = ?
		   AND lease_expires_at > clock_timestamp()
	`, reconciliationRebroadcastResolutionCode, prepared.Owner, now, now,
		prepared.CaseID, prepared.Owner, prepared.ReconciliationFencingToken)
	return requireReconciliationRebroadcastRow(result, "resolve accepted EVM reconciliation", true)
}

func markReconciliationRebroadcastAttemptAmbiguous(
	tx *gorm.DB,
	prepared PreparedReconciliationRebroadcast,
	safeErrorCode string,
	now time.Time,
) error {
	result := tx.Exec(`
		UPDATE outbound_broadcast_attempts AS attempt
		   SET status = 'ambiguous', safe_error_code = ?, safe_context = ?::jsonb,
		       completed_at = ?, updated_at = ?
		 WHERE attempt.id = ?
		   AND attempt.attempt_token = ?
		   AND attempt.signed_transaction_intent_id = ?
		   AND attempt.reconciliation_case_id = ?
		   AND attempt.reconciliation_fencing_token = ?
		   AND attempt.status = 'started'
		   AND EXISTS (
		       SELECT 1 FROM outbound_reconciliation_cases AS reconciliation
		        WHERE reconciliation.id = attempt.reconciliation_case_id
		          AND reconciliation.status = 'running'
		          AND reconciliation.lease_owner = attempt.worker_id
		          AND reconciliation.lease_fencing_token = attempt.reconciliation_fencing_token
		          AND reconciliation.lease_expires_at > clock_timestamp()
		   )
	`, safeErrorCode, reconciliationRebroadcastAmbiguousContext, now, now,
		prepared.BroadcastAttemptID, prepared.BroadcastAttemptToken,
		prepared.SignedTransactionIntentID, prepared.CaseID,
		prepared.ReconciliationFencingToken)
	return requireReconciliationRebroadcastRow(result, "mark EVM reconciliation rebroadcast ambiguous", true)
}

func finishAmbiguousReconciliationCase(
	tx *gorm.DB,
	prepared PreparedReconciliationRebroadcast,
	caseRow reconciliationRebroadcastCaseRow,
	delay time.Duration,
	safeErrorCode string,
	now time.Time,
) error {
	if caseRow.AttemptCount >= caseRow.MaxAttempts {
		result := tx.Exec(`
			UPDATE outbound_reconciliation_cases
			   SET status = 'operator_attention', next_attempt_at = NULL,
			       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
			       last_safe_error_code = ?, last_error_at = ?,
			       attention_reason_code = ?, attention_requested_at = ?, updated_at = ?
			 WHERE id = ?
			   AND status = 'running'
			   AND lease_owner = ?
			   AND lease_fencing_token = ?
			   AND lease_expires_at > clock_timestamp()
		`, safeErrorCode, now, reconciliationExhaustedCode, now, now,
			prepared.CaseID, prepared.Owner, prepared.ReconciliationFencingToken)
		return requireReconciliationRebroadcastRow(result, "escalate ambiguous EVM rebroadcast", true)
	}

	result := tx.Exec(`
		UPDATE outbound_reconciliation_cases
		   SET status = 'retry',
		       next_attempt_at = CAST(? AS timestamptz) + (? * INTERVAL '1 microsecond'),
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       last_safe_error_code = ?, last_error_at = ?, updated_at = ?
		 WHERE id = ?
		   AND status = 'running'
		   AND lease_owner = ?
		   AND lease_fencing_token = ?
		   AND lease_expires_at > clock_timestamp()
	`, now, delay.Microseconds(), safeErrorCode, now, now,
		prepared.CaseID, prepared.Owner, prepared.ReconciliationFencingToken)
	return requireReconciliationRebroadcastRow(result, "retry ambiguous EVM rebroadcast", true)
}

func appendReconciliationWithdrawalBroadcastEvent(
	tx *gorm.DB,
	prepared PreparedReconciliationRebroadcast,
	state reconciliationRebroadcastTransition,
	now time.Time,
) error {
	payload, err := reconciliationWithdrawalBroadcastPayload(prepared, state)
	if err != nil {
		return err
	}
	result := tx.Exec(`
		INSERT INTO outbox_events (
			id, project_id, deduplication_key, event_type, aggregate_type,
			aggregate_id, schema_version, payload, occurred_at, available_at, created_at
		) VALUES (?, ?, ?, 'withdrawal.broadcast', 'withdrawal', ?, 1,
		          ?::jsonb, ?, ?, ?)
	`, deterministicReconciliationRebroadcastUUID("event", prepared.CaseID,
		prepared.ReconciliationFencingToken), prepared.ProjectID,
		withdrawalBroadcastEventKey(prepared.WithdrawalID), prepared.WithdrawalID.String(),
		string(payload), now, now, now)
	if result.Error != nil {
		return fmt.Errorf("append reconciled EVM withdrawal broadcast event: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrReconciliationRebroadcastConflict
	}
	return nil
}

func verifyAcceptedReconciliationRebroadcastReplay(
	tx *gorm.DB,
	prepared PreparedReconciliationRebroadcast,
	state reconciliationRebroadcastTransition,
) error {
	caseRow, attempt, lifecycle := state.caseRow, state.attempt, state.lifecycle
	if attempt.ProviderReference == nil || *attempt.ProviderReference != state.evidence.TxHash ||
		attempt.SafeErrorCode != nil || attempt.CompletedAt == nil || !attempt.AcceptedContext ||
		caseRow.Status != "resolved" || caseRow.Owner != nil || caseRow.NextAttemptAt != nil ||
		caseRow.ResolutionCode == nil || *caseRow.ResolutionCode != reconciliationRebroadcastResolutionCode ||
		caseRow.ResolutionActorID == nil || *caseRow.ResolutionActorID != prepared.Owner ||
		caseRow.ResolvedAt == nil || !caseRow.ResolvedAt.Equal(*attempt.CompletedAt) ||
		lifecycle.NonceStatus != "broadcast" || lifecycle.NonceBroadcastAt == nil ||
		lifecycle.WithdrawalStatus != "broadcast" || lifecycle.WithdrawalLeaseOwner != nil ||
		lifecycle.WithdrawalLeaseStart != nil || lifecycle.WithdrawalLeaseEnd != nil ||
		lifecycle.WithdrawalTxHash == nil || *lifecycle.WithdrawalTxHash != state.evidence.TxHash ||
		lifecycle.WithdrawalBroadcast == nil || !lifecycle.WithdrawalBroadcast.Equal(*attempt.CompletedAt) {
		return ErrReconciliationRebroadcastConflict
	}

	payload, err := reconciliationWithdrawalBroadcastPayload(prepared, state)
	if err != nil {
		return err
	}
	var exact bool
	query := tx.Raw(`
		SELECT EXISTS (
			SELECT 1 FROM outbox_events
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
	`, deterministicReconciliationRebroadcastUUID("event", prepared.CaseID,
		prepared.ReconciliationFencingToken), prepared.ProjectID,
		withdrawalBroadcastEventKey(prepared.WithdrawalID), prepared.WithdrawalID.String(),
		string(payload), *attempt.CompletedAt, *attempt.CompletedAt, *attempt.CompletedAt).Scan(&exact)
	if query.Error != nil {
		return fmt.Errorf("verify reconciled EVM withdrawal broadcast event: %w", query.Error)
	}
	if !exact {
		return ErrReconciliationRebroadcastConflict
	}
	return nil
}

func verifyAmbiguousReconciliationRebroadcastReplay(
	state reconciliationRebroadcastTransition,
	delay time.Duration,
	safeErrorCode string,
) error {
	caseRow, attempt, lifecycle := state.caseRow, state.attempt, state.lifecycle
	if attempt.ProviderReference != nil || attempt.SafeErrorCode == nil ||
		*attempt.SafeErrorCode != safeErrorCode || attempt.CompletedAt == nil ||
		!attempt.AmbiguousContext || caseRow.Owner != nil ||
		caseRow.LastSafeErrorCode == nil || *caseRow.LastSafeErrorCode != safeErrorCode ||
		caseRow.LastErrorAt == nil || !caseRow.LastErrorAt.Equal(*attempt.CompletedAt) ||
		lifecycle.NonceStatus != "reconciliation_required" ||
		lifecycle.WithdrawalStatus != "signing" || lifecycle.WithdrawalTxHash != nil ||
		lifecycle.WithdrawalBroadcast != nil {
		return ErrReconciliationRebroadcastConflict
	}
	switch caseRow.Status {
	case "retry":
		if caseRow.AttemptCount >= caseRow.MaxAttempts || caseRow.NextAttemptAt == nil ||
			!caseRow.NextAttemptAt.Equal(attempt.CompletedAt.Add(delay)) ||
			caseRow.AttentionReasonCode != nil || caseRow.AttentionRequestedAt != nil ||
			caseRow.ResolutionCode != nil || caseRow.ResolutionActorID != nil || caseRow.ResolvedAt != nil {
			return ErrReconciliationRebroadcastConflict
		}
	case "operator_attention":
		if caseRow.AttemptCount < caseRow.MaxAttempts || caseRow.NextAttemptAt != nil ||
			caseRow.AttentionReasonCode == nil || *caseRow.AttentionReasonCode != reconciliationExhaustedCode ||
			caseRow.AttentionRequestedAt == nil || !caseRow.AttentionRequestedAt.Equal(*attempt.CompletedAt) ||
			caseRow.ResolutionCode != nil || caseRow.ResolutionActorID != nil || caseRow.ResolvedAt != nil {
			return ErrReconciliationRebroadcastConflict
		}
	default:
		return ErrReconciliationRebroadcastConflict
	}
	return nil
}

func readyReconciliationRebroadcastTransition(state reconciliationRebroadcastTransition) bool {
	return state.attempt.StartedContext && state.attempt.ProviderReference == nil &&
		state.attempt.SafeErrorCode == nil && state.attempt.CompletedAt == nil &&
		state.lifecycle.NonceStatus == "reconciliation_required" &&
		state.lifecycle.WithdrawalStatus == "signing" &&
		state.lifecycle.WithdrawalTxHash == nil && state.lifecycle.WithdrawalBroadcast == nil
}

func liveReconciliationRebroadcastLease(
	caseRow reconciliationRebroadcastCaseRow,
	lease ReconciliationLease,
) bool {
	return caseRow.Status == "running" && caseRow.Live && caseRow.Owner != nil &&
		*caseRow.Owner == lease.Owner && caseRow.Fence == lease.FencingToken
}

func livePreparedReconciliationRebroadcastLease(
	caseRow reconciliationRebroadcastCaseRow,
	prepared PreparedReconciliationRebroadcast,
) bool {
	return caseRow.Status == "running" && caseRow.Live && caseRow.Owner != nil &&
		*caseRow.Owner == prepared.Owner && caseRow.Fence == prepared.ReconciliationFencingToken
}

func reconciliationRebroadcastCaseMatchesEvidence(
	caseRow reconciliationRebroadcastCaseRow,
	evidence reconciliationEvidenceRow,
) bool {
	return caseRow.CaseID == evidence.CaseID && caseRow.ProjectID == evidence.ProjectID &&
		caseRow.BlockchainID == evidence.BlockchainID &&
		caseRow.WithdrawalID == evidence.WithdrawalID &&
		caseRow.SignedTransactionIntentID == evidence.SignedTransactionIntentID
}

func validStartedReconciliationRebroadcast(
	attempt reconciliationRebroadcastAttemptRow,
	caseRow reconciliationRebroadcastCaseRow,
	evidence reconciliationEvidenceRow,
) bool {
	return attempt.Status == "started" && attempt.StartedContext &&
		attempt.ProviderReference == nil && attempt.SafeErrorCode == nil && attempt.CompletedAt == nil &&
		attempt.ReconciliationCaseID != nil && *attempt.ReconciliationCaseID == caseRow.CaseID &&
		attempt.ReconciliationFencingToken != nil && *attempt.ReconciliationFencingToken == caseRow.Fence &&
		attempt.SignedTransactionIntentID == evidence.SignedTransactionIntentID &&
		attempt.WithdrawalID == evidence.WithdrawalID && attempt.BlockchainID == evidence.BlockchainID &&
		attempt.WithdrawalFencingToken == evidence.WithdrawalFencingToken &&
		attempt.ProviderID == *evidence.ProviderID && caseRow.Owner != nil &&
		attempt.WorkerID == *caseRow.Owner && attempt.AttemptNumber > 1 && !attempt.StartedAt.IsZero()
}

func reconciliationRebroadcastAttemptMatchesPrepared(
	attempt reconciliationRebroadcastAttemptRow,
	prepared PreparedReconciliationRebroadcast,
	caseRow reconciliationRebroadcastCaseRow,
	evidence reconciliationEvidenceRow,
) bool {
	return attempt.AttemptID == prepared.BroadcastAttemptID &&
		attempt.AttemptToken == prepared.BroadcastAttemptToken &&
		attempt.AttemptNumber == prepared.AttemptNumber &&
		attempt.SignedTransactionIntentID == prepared.SignedTransactionIntentID &&
		attempt.WithdrawalID == prepared.WithdrawalID && attempt.BlockchainID == prepared.BlockchainID &&
		attempt.WithdrawalFencingToken == prepared.WithdrawalFencingToken &&
		attempt.ReconciliationCaseID != nil && *attempt.ReconciliationCaseID == prepared.CaseID &&
		attempt.ReconciliationFencingToken != nil &&
		*attempt.ReconciliationFencingToken == prepared.ReconciliationFencingToken &&
		attempt.ProviderID == prepared.ProviderID && attempt.WorkerID == prepared.Owner &&
		attempt.StartedAt.Equal(prepared.StartedAt) && caseRow.CaseID == prepared.CaseID &&
		caseRow.ProjectID == prepared.ProjectID && caseRow.BlockchainID == prepared.BlockchainID &&
		caseRow.WithdrawalID == prepared.WithdrawalID &&
		caseRow.SignedTransactionIntentID == prepared.SignedTransactionIntentID &&
		caseRow.Fence == prepared.ReconciliationFencingToken &&
		prepared.TxHash == evidence.TxHash
}

func validReconciliationRebroadcastLifecycle(
	lifecycle reconciliationRebroadcastLifecycleRow,
	caseRow reconciliationRebroadcastCaseRow,
	evidence reconciliationEvidenceRow,
) bool {
	return lifecycle.ChainAssetID != uuid.Nil && lifecycle.NonceAllocationID != uuid.Nil &&
		lifecycle.NonceFence == evidence.WithdrawalFencingToken &&
		lifecycle.WithdrawalProjectID == caseRow.ProjectID &&
		lifecycle.WithdrawalBlockchain == caseRow.BlockchainID &&
		lifecycle.WithdrawalAssetID == lifecycle.ChainAssetID &&
		lifecycle.WithdrawalFence == evidence.WithdrawalFencingToken
}

func validReconciliationRebroadcastHolds(
	holds []reconciliationRebroadcastHoldRow,
	caseRow reconciliationRebroadcastCaseRow,
	evidence reconciliationEvidenceRow,
) bool {
	if len(holds) != 2 {
		return false
	}
	purposes := map[string]bool{}
	for _, hold := range holds {
		amount, amountErr := ledger.ParseExactAmount(hold.Amount)
		if hold.ID == uuid.Nil || hold.ReservationToken == uuid.Nil || hold.AccountID == uuid.Nil ||
			hold.ChainAssetID == uuid.Nil || amountErr != nil || amount.IsZero() ||
			hold.Amount != amount.String() || hold.Status != "active" ||
			hold.Fence != evidence.WithdrawalFencingToken ||
			hold.ProjectID != caseRow.ProjectID || hold.Blockchain != caseRow.BlockchainID ||
			(hold.Purpose != "principal" && hold.Purpose != "network_fee") || purposes[hold.Purpose] {
			return false
		}
		purposes[hold.Purpose] = true
	}
	return purposes["principal"] && purposes["network_fee"]
}

func preparedReconciliationHoldsMatch(
	prepared PreparedReconciliationRebroadcast,
	holds []reconciliationRebroadcastHoldRow,
) bool {
	for _, hold := range holds {
		switch hold.Purpose {
		case "principal":
			if hold.ID != prepared.PrincipalReservationID ||
				hold.ReservationToken != prepared.PrincipalReservationToken ||
				hold.Amount != prepared.PrincipalAmount {
				return false
			}
		case "network_fee":
			if hold.ID != prepared.FeeReservationID ||
				hold.ReservationToken != prepared.FeeReservationToken ||
				hold.Amount != prepared.MaximumFeeAmount {
				return false
			}
		default:
			return false
		}
	}
	return len(holds) == 2
}

func preparedReconciliationRebroadcast(
	caseRow reconciliationRebroadcastCaseRow,
	evidence reconciliationEvidenceRow,
	lifecycle reconciliationRebroadcastLifecycleRow,
	holds []reconciliationRebroadcastHoldRow,
	attempt reconciliationRebroadcastAttemptRow,
	sendRequired bool,
) PreparedReconciliationRebroadcast {
	var principal, fee reconciliationRebroadcastHoldRow
	for _, hold := range holds {
		if hold.Purpose == "principal" {
			principal = hold
		} else if hold.Purpose == "network_fee" {
			fee = hold
		}
	}
	return PreparedReconciliationRebroadcast{
		CaseID: caseRow.CaseID, ProjectID: caseRow.ProjectID,
		BlockchainID: caseRow.BlockchainID, WithdrawalID: caseRow.WithdrawalID,
		SignedTransactionIntentID: caseRow.SignedTransactionIntentID,
		NonceAllocationID:         lifecycle.NonceAllocationID,
		BroadcastAttemptID:        attempt.AttemptID, BroadcastAttemptToken: attempt.AttemptToken,
		ReconciliationFencingToken: caseRow.Fence,
		WithdrawalFencingToken:     evidence.WithdrawalFencingToken,
		ClaimedAttemptCount:        caseRow.AttemptCount,
		AttemptNumber:              attempt.AttemptNumber,
		Owner:                      attempt.WorkerID,
		ProviderID:                 attempt.ProviderID,
		TxHash:                     evidence.TxHash,
		StartedAt:                  attempt.StartedAt.UTC(),
		SendRequired:               sendRequired,
		PrincipalReservationID:     principal.ID,
		PrincipalReservationToken:  principal.ReservationToken,
		PrincipalAmount:            principal.Amount,
		FeeReservationID:           fee.ID,
		FeeReservationToken:        fee.ReservationToken,
		MaximumFeeAmount:           fee.Amount,
		signedTransactionBytes:     bytes.Clone(evidence.SignedTransactionBytes),
	}
}

func validPreparedReconciliationRebroadcast(prepared PreparedReconciliationRebroadcast) bool {
	return prepared.CaseID != uuid.Nil && prepared.ProjectID != uuid.Nil &&
		prepared.BlockchainID != uuid.Nil && prepared.WithdrawalID != uuid.Nil &&
		prepared.SignedTransactionIntentID != uuid.Nil && prepared.NonceAllocationID != uuid.Nil &&
		prepared.BroadcastAttemptID != uuid.Nil &&
		prepared.BroadcastAttemptToken != uuid.Nil && prepared.ReconciliationFencingToken > 0 &&
		prepared.WithdrawalFencingToken > 0 && prepared.ClaimedAttemptCount > 0 && prepared.AttemptNumber > 1 &&
		prepared.PrincipalReservationID != uuid.Nil && prepared.PrincipalReservationToken != uuid.Nil &&
		prepared.FeeReservationID != uuid.Nil && prepared.FeeReservationToken != uuid.Nil &&
		prepared.PrincipalAmount != "" && prepared.MaximumFeeAmount != "" &&
		validReconciliationOwner(prepared.Owner) && providerIDPattern.MatchString(prepared.ProviderID) &&
		canonicalEVMTransactionHash(prepared.TxHash) && !prepared.StartedAt.IsZero()
}

func reconciliationWithdrawalBroadcastPayload(
	prepared PreparedReconciliationRebroadcast,
	state reconciliationRebroadcastTransition,
) ([]byte, error) {
	payload, err := json.Marshal(withdrawalBroadcastPayload{
		WithdrawalID:              prepared.WithdrawalID.String(),
		NetworkID:                 prepared.BlockchainID.String(),
		AssetID:                   state.lifecycle.ChainAssetID.String(),
		TxHash:                    state.evidence.TxHash,
		Status:                    "broadcast",
		BroadcastAttemptID:        prepared.BroadcastAttemptID.String(),
		SignedTransactionIntentID: prepared.SignedTransactionIntentID.String(),
	})
	if err != nil {
		return nil, errors.New("encode safe reconciled EVM withdrawal broadcast event")
	}
	return payload, nil
}

func deterministicReconciliationRebroadcastUUID(kind string, caseID uuid.UUID, fence int64) uuid.UUID {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(fmt.Sprintf(
		"fiatless:evm:reconciliation-rebroadcast:%s:%d:%s", caseID, fence, kind,
	)))
}

func requireReconciliationRebroadcastRow(result *gorm.DB, operation string, leaseLost bool) error {
	if result.Error != nil {
		return fmt.Errorf("%s: %w", operation, result.Error)
	}
	if result.RowsAffected != 1 {
		if leaseLost {
			return ErrReconciliationLeaseLost
		}
		return ErrReconciliationRebroadcastConflict
	}
	return nil
}

func normalizeReconciliationRebroadcastError(err error) error {
	if err == nil || errors.Is(err, ErrInvalidReconciliationRebroadcast) ||
		errors.Is(err, ErrReconciliationRebroadcastConflict) ||
		errors.Is(err, ErrReconciliationLeaseLost) {
		return err
	}
	var databaseError *pgconn.PgError
	if errors.As(err, &databaseError) {
		switch databaseError.Code {
		case "40001":
			return ErrReconciliationLeaseLost
		case "23503", "23505", "23514", "55000":
			return ErrReconciliationRebroadcastConflict
		}
	}
	return err
}
