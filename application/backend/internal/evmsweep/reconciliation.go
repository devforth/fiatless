package evmsweep

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	maxSweepReconciliationLeaseDuration = 5 * time.Minute
	maxSweepReconciliationRetryDelay    = 24 * time.Hour

	sweepReconciliationLeaseExpiredCode    = "reconciliation_lease_expired"
	sweepReconciliationExhaustedCode       = "reconciliation_attempts_exhausted"
	sweepReconciliationEvidenceInvalidCode = "reconciliation_evidence_invalid"
	sweepReconciliationBytesMismatchCode   = "reconciliation_observed_bytes_mismatch"
	sweepReconciliationNonceAheadCode      = "reconciliation_nonce_ahead"
	sweepReconciliationNonceBehindCode     = "reconciliation_nonce_behind"
	sweepReconciliationPreSendFailedCode   = "reconciliation_pre_send_failed"
	sweepReconciliationSendAmbiguousCode   = "reconciliation_send_ambiguous"
	sweepReconciliationCallbackInvalidCode = "reconciliation_callback_contract_invalid"

	sweepReconciliationObservedResolution    = "observed_exact_transaction"
	sweepReconciliationRebroadcastResolution = "rebroadcast_accepted"
)

var (
	ErrNoSweepReconciliation          = errors.New("no ready EVM sweep reconciliation work")
	ErrSweepReconciliationLeaseLost   = errors.New("EVM sweep reconciliation lease lost")
	ErrSweepReconciliationConflict    = errors.New("EVM sweep reconciliation conflicts with persisted evidence")
	ErrSweepReconciliationEscalated   = errors.New("EVM sweep reconciliation requires operator attention")
	ErrSweepReconciliationUnavailable = errors.New(
		"EVM sweep reconciliation is temporarily unavailable",
	)
	ErrInvalidSweepReconciliation = errors.New("invalid EVM sweep reconciliation request")
)

// SweepReconciliationLease identifies one immutable signed transaction and
// its database-fenced reconciliation ownership. It intentionally contains no
// signer reference or signed bytes.
type SweepReconciliationLease struct {
	CaseID                        uuid.UUID
	SessionID                     uuid.UUID
	ItemID                        uuid.UUID
	ExecutionID                   uuid.UUID
	ProjectID                     uuid.UUID
	BlockchainID                  uuid.UUID
	ChainAssetID                  uuid.UUID
	NonceStateID                  uuid.UUID
	NonceAllocationID             uuid.UUID
	SignedTransactionIntentID     uuid.UUID
	OriginalBroadcastAttemptID    uuid.UUID
	OriginalBroadcastAttemptToken uuid.UUID

	SourceAddress string
	Nonce         uint64
	TxHash        string
	ProviderID    string

	Owner        string
	FencingToken int64
	AttemptCount int
	MaxAttempts  int
	AcquiredAt   time.Time
	ExpiresAt    time.Time
}

func (lease SweepReconciliationLease) String() string {
	return fmt.Sprintf(
		"SweepReconciliationLease{case=%s execution=%s intent=%s tx_hash=%s provider=%s owner=%s fence=%d attempt_count=%d/%d acquired_at=%s expires_at=%s}",
		lease.CaseID,
		lease.ExecutionID,
		lease.SignedTransactionIntentID,
		lease.TxHash,
		lease.ProviderID,
		lease.Owner,
		lease.FencingToken,
		lease.AttemptCount,
		lease.MaxAttempts,
		lease.AcquiredAt.Format(time.RFC3339Nano),
		lease.ExpiresAt.Format(time.RFC3339Nano),
	)
}

func (lease SweepReconciliationLease) GoString() string { return lease.String() }

type SweepReconciliationObservationKind string

const (
	SweepReconciliationFound    SweepReconciliationObservationKind = "found"
	SweepReconciliationNotFound SweepReconciliationObservationKind = "not_found"
)

// SweepReconciliationObservation is the result of querying the exact
// persisted transaction hash. NotFound must only be used for an explicit
// provider not-found result; transport and decode errors are retries.
type SweepReconciliationObservation struct {
	Kind         SweepReconciliationObservationKind
	ProviderID   string
	TxHash       string
	PendingNonce uint64

	transactionBytes []byte
}

func NewFoundSweepReconciliationObservation(
	providerID string,
	txHash string,
	transactionBytes []byte,
) (SweepReconciliationObservation, error) {
	observation := SweepReconciliationObservation{
		Kind:             SweepReconciliationFound,
		ProviderID:       providerID,
		TxHash:           txHash,
		transactionBytes: bytes.Clone(transactionBytes),
	}
	if !validSweepReconciliationObservation(observation) {
		return SweepReconciliationObservation{}, ErrInvalidSweepReconciliation
	}
	return observation, nil
}

func NewNotFoundSweepReconciliationObservation(
	providerID string,
	pendingNonce uint64,
) (SweepReconciliationObservation, error) {
	observation := SweepReconciliationObservation{
		Kind:         SweepReconciliationNotFound,
		ProviderID:   providerID,
		PendingNonce: pendingNonce,
	}
	if !validSweepReconciliationObservation(observation) {
		return SweepReconciliationObservation{}, ErrInvalidSweepReconciliation
	}
	return observation, nil
}

func (observation SweepReconciliationObservation) TransactionBytes() []byte {
	return bytes.Clone(observation.transactionBytes)
}

func (observation SweepReconciliationObservation) String() string {
	return fmt.Sprintf(
		"SweepReconciliationObservation{kind=%s provider=%s tx_hash=%s pending_nonce=%d transaction_bytes=[REDACTED]}",
		observation.Kind,
		observation.ProviderID,
		observation.TxHash,
		observation.PendingNonce,
	)
}

func (observation SweepReconciliationObservation) GoString() string {
	return observation.String()
}

type SweepReconciliationOutcomeKind string

const (
	SweepReconciliationResolvedNoSend       SweepReconciliationOutcomeKind = "resolved_no_send"
	SweepReconciliationAttentionNoSend      SweepReconciliationOutcomeKind = "operator_attention_no_send"
	SweepReconciliationRetryNoSend          SweepReconciliationOutcomeKind = "retry_no_send"
	SweepReconciliationRebroadcastStarted   SweepReconciliationOutcomeKind = "rebroadcast_started"
	SweepReconciliationRebroadcastAccepted  SweepReconciliationOutcomeKind = "rebroadcast_accepted"
	SweepReconciliationRebroadcastAmbiguous SweepReconciliationOutcomeKind = "rebroadcast_ambiguous"
)

// SweepReconciliationOutcome is safe to log and deterministic on replay.
type SweepReconciliationOutcome struct {
	Kind               SweepReconciliationOutcomeKind
	CaseID             uuid.UUID
	BroadcastAttemptID uuid.UUID
	AttemptNumber      int
	TxHash             string
	Code               string
}

// SweepRebroadcastAuthorization is a database identity, not permission to
// send. RebroadcastSweepReconciliation must re-lock and revalidate it before
// entering the callback.
type SweepRebroadcastAuthorization struct {
	CaseID                    uuid.UUID
	SessionID                 uuid.UUID
	ItemID                    uuid.UUID
	ExecutionID               uuid.UUID
	ProjectID                 uuid.UUID
	BlockchainID              uuid.UUID
	ChainAssetID              uuid.UUID
	NonceStateID              uuid.UUID
	NonceAllocationID         uuid.UUID
	SignedTransactionIntentID uuid.UUID
	BroadcastAttemptID        uuid.UUID
	BroadcastAttemptToken     uuid.UUID
	SourceAddress             string
	Nonce                     uint64
	TxHash                    string
	ProviderID                string
	Owner                     string
	ReconciliationFence       int64
	AttemptNumber             int
}

func (authorization SweepRebroadcastAuthorization) String() string {
	return fmt.Sprintf(
		"SweepRebroadcastAuthorization{case=%s attempt=%s execution=%s tx_hash=%s provider=%s owner=%s fence=%d nonce=%d}",
		authorization.CaseID,
		authorization.BroadcastAttemptID,
		authorization.ExecutionID,
		authorization.TxHash,
		authorization.ProviderID,
		authorization.Owner,
		authorization.ReconciliationFence,
		authorization.Nonce,
	)
}

func (authorization SweepRebroadcastAuthorization) GoString() string {
	return authorization.String()
}

// SweepRebroadcastRequest is constructed only after final database locks and
// evidence verification. SignedTransactionBytes returns a defensive copy.
type SweepRebroadcastRequest struct {
	BlockchainID  uuid.UUID
	SourceAddress string
	Nonce         uint64
	TxHash        string

	signedTransactionBytes []byte
}

func (request SweepRebroadcastRequest) SignedTransactionBytes() []byte {
	return bytes.Clone(request.signedTransactionBytes)
}

func (request SweepRebroadcastRequest) String() string {
	return fmt.Sprintf(
		"SweepRebroadcastRequest{blockchain=%s source=%s nonce=%d tx_hash=%s signed_bytes=[REDACTED]}",
		request.BlockchainID,
		request.SourceAddress,
		request.Nonce,
		request.TxHash,
	)
}

func (request SweepRebroadcastRequest) GoString() string { return request.String() }

type SweepPendingNonceCallback func(
	context.Context,
	uuid.UUID,
	string,
) (uint64, error)

type SweepRawSendCallback func(
	context.Context,
	SweepRebroadcastRequest,
) (string, error)

// ClaimSweepReconciliation claims one due case using the same session-first
// lock order as preparation and cancellation. An expired running case first
// terminalizes any current-fence started attempt as ambiguous.
func (s *ExecutionStore) ClaimSweepReconciliation(
	ctx context.Context,
	owner string,
	leaseDuration time.Duration,
	networkIDs []uuid.UUID,
) (*SweepReconciliationLease, error) {
	owner = strings.TrimSpace(owner)
	allowed, err := normalizeExecutionNetworks(networkIDs)
	if s == nil || s.db == nil || ctx == nil || err != nil ||
		!validSweepReconciliationOwner(owner) ||
		!validSweepReconciliationLeaseDuration(leaseDuration) {
		return nil, ErrInvalidSweepReconciliation
	}

	var claimed SweepReconciliationLease
	escalated := false
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		locator, found, err := findSweepReconciliationCandidate(tx, allowed)
		if err != nil || !found {
			if err != nil {
				return err
			}
			return ErrNoSweepReconciliation
		}
		located, err := locateSweepBroadcast(tx, locator)
		if err != nil {
			return err
		}
		state, err := lockSweepBroadcastState(tx, s, located, false)
		if err != nil {
			return err
		}
		if !validSweepReconciliationRootState(state) {
			return ErrSweepReconciliationConflict
		}
		reconciliation := *state.Reconciliation
		evidenceValid := verifySweepBroadcastEvidence(state) == nil

		if reconciliation.Status == "running" {
			expired, err := lockedSweepReconciliationExpired(tx, reconciliation)
			if err != nil {
				return err
			}
			if !expired {
				return ErrNoSweepReconciliation
			}
			if err := recoverExpiredSweepReconciliation(
				tx,
				state,
				&reconciliation,
				evidenceValid,
			); err != nil {
				return err
			}
			if reconciliation.Status == "operator_attention" {
				escalated = true
				return nil
			}
		}
		if (reconciliation.Status == "pending" ||
			reconciliation.Status == "retry") &&
			reconciliation.AttemptCount >= reconciliation.MaxAttempts {
			if err := escalateQueuedSweepReconciliation(
				tx,
				reconciliation,
				sweepReconciliationExhaustedCode,
			); err != nil {
				return err
			}
			escalated = true
			return nil
		}
		reconciliation, err = claimReadySweepReconciliation(
			tx,
			state.Locator,
			reconciliation,
			owner,
			leaseDuration,
		)
		if err != nil {
			return err
		}
		state.Reconciliation = &reconciliation
		if !evidenceValid {
			if err := requestSweepReconciliationAttention(
				tx,
				reconciliation,
				sweepReconciliationEvidenceInvalidCode,
				sweepReconciliationEvidenceInvalidCode,
			); err != nil {
				return err
			}
			escalated = true
			return nil
		}
		lease, err := sweepReconciliationLeaseFromState(state)
		if err != nil {
			return err
		}
		claimed = lease
		return nil
	})
	if err != nil {
		return nil, normalizeSweepReconciliationError(err)
	}
	if escalated {
		return nil, ErrSweepReconciliationEscalated
	}
	if claimed.CaseID == uuid.Nil {
		return nil, ErrNoSweepReconciliation
	}
	return &claimed, nil
}

func findSweepReconciliationCandidate(
	tx *gorm.DB,
	networkIDs []uuid.UUID,
) (sweepBroadcastLocator, bool, error) {
	var locator sweepBroadcastLocator
	result := tx.Raw(`
		WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
		SELECT execution.id AS execution_id,
		       execution.evm_sweep_item_id AS item_id,
		       execution.session_id, execution.project_id,
		       execution.blockchain_id, execution.chain_asset_id,
		       allocation.nonce_state_id,
		       allocation.id AS allocation_id,
		       intent.id AS intent_id,
		       root_attempt.id AS attempt_id,
		       root_attempt.attempt_token,
		       reconciliation.id AS reconciliation_id,
		       root_attempt.status AS attempt_status
		  FROM evm_sweep_reconciliation_cases AS reconciliation
		  JOIN evm_sweep_leg_executions AS execution
		    ON execution.id = reconciliation.evm_sweep_leg_execution_id
		   AND execution.project_id = reconciliation.project_id
		   AND execution.blockchain_id = reconciliation.blockchain_id
		  JOIN evm_sweep_signed_transaction_intents AS intent
		    ON intent.id = reconciliation.signed_transaction_intent_id
		   AND intent.evm_sweep_leg_execution_id = execution.id
		   AND intent.blockchain_id = execution.blockchain_id
		  JOIN evm_sweep_nonce_allocations AS allocation
		    ON allocation.id = intent.evm_sweep_nonce_allocation_id
		   AND allocation.evm_sweep_leg_execution_id = execution.id
		   AND allocation.blockchain_id = execution.blockchain_id
		  JOIN evm_sweep_broadcast_attempts AS root_attempt
		    ON root_attempt.id = reconciliation.broadcast_attempt_id
		   AND root_attempt.signed_transaction_intent_id = intent.id
		   AND root_attempt.evm_sweep_leg_execution_id = execution.id
		   AND root_attempt.blockchain_id = execution.blockchain_id
		 CROSS JOIN db_time
		 WHERE reconciliation.blockchain_id IN ?
		   AND (
		       (
		           reconciliation.status IN ('pending','retry') AND
		           reconciliation.next_attempt_at <= db_time.now
		       ) OR (
		           reconciliation.status = 'running' AND
		           reconciliation.lease_expires_at <= db_time.now
		       )
		   )
		 ORDER BY
		       CASE WHEN reconciliation.status = 'running' THEN 0 ELSE 1 END,
		       COALESCE(
		           reconciliation.lease_expires_at,
		           reconciliation.next_attempt_at
		       ),
		       reconciliation.created_at,
		       reconciliation.id
		 LIMIT 1
	`, networkIDs).Scan(&locator)
	if result.Error != nil {
		return sweepBroadcastLocator{}, false,
			fmt.Errorf("find EVM sweep reconciliation candidate: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return sweepBroadcastLocator{}, false, nil
	}
	if !locator.valid() || locator.ReconciliationID == uuid.Nil {
		return sweepBroadcastLocator{}, false, ErrSweepReconciliationConflict
	}
	return locator, true, nil
}

func lockedSweepReconciliationExpired(
	tx *gorm.DB,
	reconciliation sweepBroadcastReconciliationRow,
) (bool, error) {
	var expired bool
	result := tx.Raw(`
		SELECT status = 'running' AND
		       lease_expires_at IS NOT NULL AND
		       lease_expires_at <= clock_timestamp() AS expired
		  FROM evm_sweep_reconciliation_cases
		 WHERE id = ? AND lease_fencing_token = ?
	`, reconciliation.ID, reconciliation.LeaseFence).Scan(&expired)
	if result.Error != nil {
		return false,
			fmt.Errorf("verify expired EVM sweep reconciliation: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return false, ErrSweepReconciliationLeaseLost
	}
	return expired, nil
}

func escalateQueuedSweepReconciliation(
	tx *gorm.DB,
	reconciliation sweepBroadcastReconciliationRow,
	safeCode string,
) error {
	if !validSweepBroadcastCode(safeCode) {
		return ErrSweepReconciliationConflict
	}
	result := tx.Exec(`
		UPDATE evm_sweep_reconciliation_cases
		   SET status = 'operator_attention', next_attempt_at = NULL,
		       last_safe_error_code = ?, last_error_at = clock_timestamp(),
		       attention_reason_code = ?,
		       attention_requested_at = clock_timestamp(),
		       updated_at = clock_timestamp()
		 WHERE id = ? AND status IN ('pending','retry')
		   AND attempt_count >= max_attempts
		   AND lease_owner IS NULL AND lease_acquired_at IS NULL
		   AND lease_expires_at IS NULL
	`, safeCode, sweepReconciliationExhaustedCode, reconciliation.ID)
	return requireSweepReconciliationRow(result)
}

func validSweepReconciliationRootState(state sweepBroadcastState) bool {
	if state.Reconciliation == nil ||
		!state.structuralIdentityValid() ||
		state.Locator.ReconciliationID != state.Reconciliation.ID ||
		state.Reconciliation.ProjectID != state.Session.ProjectID ||
		state.Reconciliation.BlockchainID != state.Session.BlockchainID ||
		state.Reconciliation.ExecutionID != state.Execution.ExecutionID ||
		state.Reconciliation.IntentID != state.Intent.ID ||
		state.Reconciliation.AttemptID != state.Attempt.ID ||
		state.Reconciliation.Generation != 1 ||
		state.Reconciliation.MaxAttempts <= 0 ||
		state.Reconciliation.AttemptCount < 0 ||
		state.Reconciliation.AttemptCount > state.Reconciliation.MaxAttempts ||
		state.Attempt.AttemptNumber != 1 ||
		state.Attempt.ReconciliationID != nil ||
		state.Attempt.ReconciliationFence != nil ||
		(state.Attempt.Status != "rejected" &&
			state.Attempt.Status != "ambiguous") ||
		state.Attempt.CompletedAt == nil ||
		state.Attempt.ProviderReference != nil ||
		state.Attempt.SafeErrorCode == nil ||
		!validSweepBroadcastCode(*state.Attempt.SafeErrorCode) ||
		state.Execution.Status != "reconciliation_required" ||
		state.Allocation.Status != "reconciliation_required" ||
		state.Allocation.BroadcastAt != nil ||
		state.Allocation.TerminalAt != nil {
		return false
	}
	if state.Attempt.Status == "rejected" {
		return state.Attempt.RejectedContext
	}
	return state.Attempt.AmbiguousContext
}

func recoverExpiredSweepReconciliation(
	tx *gorm.DB,
	state sweepBroadcastState,
	reconciliation *sweepBroadcastReconciliationRow,
	evidenceValid bool,
) error {
	if reconciliation == nil ||
		reconciliation.Status != "running" ||
		reconciliation.LeaseOwner == nil ||
		reconciliation.LeaseExpiresAt == nil {
		return ErrSweepReconciliationLeaseLost
	}
	safeCode := sweepReconciliationLeaseExpiredCode
	if !evidenceValid {
		safeCode = sweepReconciliationEvidenceInvalidCode
	}
	for _, attempt := range state.Attempts {
		if attempt.ReconciliationID == nil ||
			attempt.ReconciliationFence == nil ||
			*attempt.ReconciliationID != reconciliation.ID ||
			*attempt.ReconciliationFence != reconciliation.LeaseFence {
			continue
		}
		if attempt.Status == "started" {
			if err := terminalizeSweepRebroadcastAttempt(
				tx,
				attempt,
				"ambiguous",
				safeCode,
			); err != nil {
				return err
			}
		}
		break
	}
	if !evidenceValid || reconciliation.AttemptCount >= reconciliation.MaxAttempts {
		reason := sweepReconciliationExhaustedCode
		if !evidenceValid {
			reason = sweepReconciliationEvidenceInvalidCode
		}
		if err := requestSweepReconciliationAttention(
			tx,
			*reconciliation,
			safeCode,
			reason,
		); err != nil {
			return err
		}
		reconciliation.Status = "operator_attention"
		return nil
	}
	result := tx.Exec(`
		UPDATE evm_sweep_reconciliation_cases
		   SET status = 'retry', next_attempt_at = clock_timestamp(),
		       lease_owner = NULL, lease_acquired_at = NULL,
		       lease_expires_at = NULL,
		       last_safe_error_code = ?, last_error_at = clock_timestamp(),
		       updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'running'
		   AND lease_owner = ? AND lease_fencing_token = ?
		   AND lease_expires_at <= clock_timestamp()
	`, safeCode, reconciliation.ID, *reconciliation.LeaseOwner,
		reconciliation.LeaseFence)
	if err := requireSweepReconciliationRow(result); err != nil {
		return err
	}
	reconciliation.Status = "retry"
	reconciliation.LeaseOwner = nil
	reconciliation.LeaseAcquiredAt = nil
	reconciliation.LeaseExpiresAt = nil
	return nil
}

func claimReadySweepReconciliation(
	tx *gorm.DB,
	locator sweepBroadcastLocator,
	reconciliation sweepBroadcastReconciliationRow,
	owner string,
	leaseDuration time.Duration,
) (sweepBroadcastReconciliationRow, error) {
	result := tx.Exec(`
		WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
		UPDATE evm_sweep_reconciliation_cases AS reconciliation
		   SET status = 'running',
		       attempt_count = reconciliation.attempt_count + 1,
		       next_attempt_at = NULL,
		       last_attempt_at = db_time.now,
		       lease_owner = ?,
		       lease_acquired_at = db_time.now,
		       lease_expires_at =
		           db_time.now + (? * INTERVAL '1 microsecond'),
		       lease_fencing_token =
		           reconciliation.lease_fencing_token + 1,
		       updated_at = db_time.now
		  FROM db_time
		 WHERE reconciliation.id = ?
		   AND reconciliation.status IN ('pending','retry')
		   AND reconciliation.next_attempt_at <= db_time.now
		   AND reconciliation.attempt_count < reconciliation.max_attempts
	`, owner, leaseDuration.Microseconds(), reconciliation.ID)
	if err := requireSweepReconciliationRow(result); err != nil {
		return sweepBroadcastReconciliationRow{}, err
	}
	reloaded, err := lockSweepBroadcastReconciliation(
		tx,
		reconciliation.ID,
		locator,
	)
	if err != nil {
		return sweepBroadcastReconciliationRow{}, err
	}
	if reloaded.Status != "running" ||
		reloaded.LeaseOwner == nil ||
		*reloaded.LeaseOwner != owner ||
		reloaded.LeaseAcquiredAt == nil ||
		reloaded.LeaseExpiresAt == nil ||
		reloaded.LeaseFence != reconciliation.LeaseFence+1 ||
		reloaded.AttemptCount != reconciliation.AttemptCount+1 {
		return sweepBroadcastReconciliationRow{},
			ErrSweepReconciliationLeaseLost
	}
	return reloaded, nil
}

func sweepReconciliationLeaseFromState(
	state sweepBroadcastState,
) (SweepReconciliationLease, error) {
	if state.Reconciliation == nil ||
		state.Reconciliation.Status != "running" ||
		state.Reconciliation.LeaseOwner == nil ||
		state.Reconciliation.LeaseAcquiredAt == nil ||
		state.Reconciliation.LeaseExpiresAt == nil {
		return SweepReconciliationLease{}, ErrSweepReconciliationConflict
	}
	nonce, err := strconv.ParseUint(state.Allocation.Nonce, 10, 64)
	if err != nil {
		return SweepReconciliationLease{}, ErrSweepReconciliationConflict
	}
	lease := SweepReconciliationLease{
		CaseID:                        state.Reconciliation.ID,
		SessionID:                     state.Session.SessionID,
		ItemID:                        state.Item.ItemID,
		ExecutionID:                   state.Execution.ExecutionID,
		ProjectID:                     state.Session.ProjectID,
		BlockchainID:                  state.Session.BlockchainID,
		ChainAssetID:                  state.Session.ChainAssetID,
		NonceStateID:                  state.NonceState.ID,
		NonceAllocationID:             state.Allocation.ID,
		SignedTransactionIntentID:     state.Intent.ID,
		OriginalBroadcastAttemptID:    state.Attempt.ID,
		OriginalBroadcastAttemptToken: state.Attempt.AttemptToken,
		SourceAddress:                 state.Execution.SourceAddress,
		Nonce:                         nonce,
		TxHash:                        state.Intent.TxHash,
		ProviderID:                    state.Attempt.Provider,
		Owner:                         *state.Reconciliation.LeaseOwner,
		FencingToken:                  state.Reconciliation.LeaseFence,
		AttemptCount:                  state.Reconciliation.AttemptCount,
		MaxAttempts:                   state.Reconciliation.MaxAttempts,
		AcquiredAt:                    state.Reconciliation.LeaseAcquiredAt.UTC(),
		ExpiresAt:                     state.Reconciliation.LeaseExpiresAt.UTC(),
	}
	if !validSweepReconciliationLease(lease) {
		return SweepReconciliationLease{}, ErrSweepReconciliationConflict
	}
	return lease, nil
}

func terminalizeSweepRebroadcastAttempt(
	tx *gorm.DB,
	attempt sweepBroadcastAttemptRow,
	status string,
	safeCode string,
) error {
	if attempt.ID == uuid.Nil ||
		(status != "rejected" && status != "ambiguous") ||
		!validSweepBroadcastCode(safeCode) {
		return ErrSweepReconciliationConflict
	}
	safeContext := sweepBroadcastRejectedContext
	if status == "ambiguous" {
		safeContext = sweepBroadcastAmbiguousContext
	}
	result := tx.Exec(`
		UPDATE evm_sweep_broadcast_attempts
		   SET status = ?, safe_error_code = ?,
		       safe_context = ?::jsonb,
		       completed_at = clock_timestamp(),
		       updated_at = clock_timestamp()
		 WHERE id = ? AND signed_transaction_intent_id = ?
		   AND evm_sweep_leg_execution_id = ? AND blockchain_id = ?
		   AND attempt_token = ? AND status = 'started'
	`, status, safeCode, safeContext, attempt.ID, attempt.IntentID,
		attempt.ExecutionID, attempt.BlockchainID, attempt.AttemptToken)
	return requireSweepReconciliationRow(result)
}

func requestSweepReconciliationAttention(
	tx *gorm.DB,
	reconciliation sweepBroadcastReconciliationRow,
	safeCode string,
	reasonCode string,
) error {
	if reconciliation.LeaseOwner == nil ||
		!validSweepBroadcastCode(safeCode) ||
		!validSweepBroadcastCode(reasonCode) {
		return ErrSweepReconciliationConflict
	}
	result := tx.Exec(`
		UPDATE evm_sweep_reconciliation_cases
		   SET status = 'operator_attention', next_attempt_at = NULL,
		       lease_owner = NULL, lease_acquired_at = NULL,
		       lease_expires_at = NULL,
		       last_safe_error_code = ?, last_error_at = clock_timestamp(),
		       attention_reason_code = ?,
		       attention_requested_at = clock_timestamp(),
		       updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'running'
		   AND lease_owner = ? AND lease_fencing_token = ?
	`, safeCode, reasonCode, reconciliation.ID,
		*reconciliation.LeaseOwner, reconciliation.LeaseFence)
	return requireSweepReconciliationRow(result)
}

func requireSweepReconciliationRow(result *gorm.DB) error {
	if result == nil || result.Error != nil {
		if result != nil {
			return result.Error
		}
		return ErrSweepReconciliationConflict
	}
	if result.RowsAffected != 1 {
		return ErrSweepReconciliationLeaseLost
	}
	return nil
}

func sweepReconciliationLocatorFromLease(
	lease SweepReconciliationLease,
) sweepBroadcastLocator {
	return sweepBroadcastLocator{
		ExecutionID:      lease.ExecutionID,
		ItemID:           lease.ItemID,
		SessionID:        lease.SessionID,
		ProjectID:        lease.ProjectID,
		BlockchainID:     lease.BlockchainID,
		ChainAssetID:     lease.ChainAssetID,
		NonceStateID:     lease.NonceStateID,
		AllocationID:     lease.NonceAllocationID,
		IntentID:         lease.SignedTransactionIntentID,
		AttemptID:        lease.OriginalBroadcastAttemptID,
		AttemptToken:     lease.OriginalBroadcastAttemptToken,
		ReconciliationID: lease.CaseID,
	}
}

func sweepReconciliationStateMatchesLease(
	state sweepBroadcastState,
	lease SweepReconciliationLease,
) bool {
	return validSweepReconciliationRootState(state) &&
		sweepReconciliationIdentityMatchesLease(state, lease)
}

func sweepReconciliationIdentityMatchesLease(
	state sweepBroadcastState,
	lease SweepReconciliationLease,
) bool {
	if state.Reconciliation == nil ||
		!state.structuralIdentityValid() ||
		state.Reconciliation.ID != lease.CaseID ||
		state.Session.SessionID != lease.SessionID ||
		state.Item.ItemID != lease.ItemID ||
		state.Execution.ExecutionID != lease.ExecutionID ||
		state.Session.ProjectID != lease.ProjectID ||
		state.Session.BlockchainID != lease.BlockchainID ||
		state.Session.ChainAssetID != lease.ChainAssetID ||
		state.NonceState.ID != lease.NonceStateID ||
		state.Allocation.ID != lease.NonceAllocationID ||
		state.Intent.ID != lease.SignedTransactionIntentID ||
		state.Attempt.ID != lease.OriginalBroadcastAttemptID ||
		state.Attempt.AttemptToken != lease.OriginalBroadcastAttemptToken ||
		state.Execution.SourceAddress != lease.SourceAddress ||
		state.Intent.TxHash != lease.TxHash ||
		state.Attempt.Provider != lease.ProviderID ||
		state.Reconciliation.ProjectID != state.Session.ProjectID ||
		state.Reconciliation.BlockchainID != state.Session.BlockchainID ||
		state.Reconciliation.ExecutionID != state.Execution.ExecutionID ||
		state.Reconciliation.IntentID != state.Intent.ID ||
		state.Reconciliation.AttemptID != state.Attempt.ID {
		return false
	}
	nonce, err := strconv.ParseUint(state.Allocation.Nonce, 10, 64)
	return err == nil && nonce == lease.Nonce
}

// RenewSweepReconciliation extends only the same live owner/fence and reloads
// exact evidence instead of trusting caller-held bytes or status.
func (s *ExecutionStore) RenewSweepReconciliation(
	ctx context.Context,
	lease SweepReconciliationLease,
	leaseDuration time.Duration,
) (*SweepReconciliationLease, error) {
	if s == nil || s.db == nil || ctx == nil ||
		!validSweepReconciliationLease(lease) ||
		!validSweepReconciliationLeaseDuration(leaseDuration) {
		return nil, ErrInvalidSweepReconciliation
	}
	var renewed SweepReconciliationLease
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		locator, err := locateSweepBroadcast(
			tx,
			sweepReconciliationLocatorFromLease(lease),
		)
		if err != nil {
			return err
		}
		state, err := lockSweepBroadcastState(tx, s, locator, false)
		if err != nil {
			return err
		}
		if !sweepReconciliationStateMatchesLease(state, lease) ||
			verifySweepBroadcastEvidence(state) != nil ||
			state.Reconciliation.Status != "running" ||
			state.Reconciliation.LeaseOwner == nil ||
			*state.Reconciliation.LeaseOwner != lease.Owner ||
			state.Reconciliation.LeaseFence != lease.FencingToken {
			return ErrSweepReconciliationLeaseLost
		}
		result := tx.Exec(`
			UPDATE evm_sweep_reconciliation_cases
			   SET lease_expires_at = GREATEST(
			           lease_expires_at,
			           clock_timestamp() + (? * INTERVAL '1 microsecond')
			       ),
			       updated_at = clock_timestamp()
			 WHERE id = ? AND status = 'running'
			   AND lease_owner = ? AND lease_fencing_token = ?
			   AND lease_expires_at > clock_timestamp()
		`, leaseDuration.Microseconds(), lease.CaseID,
			lease.Owner, lease.FencingToken)
		if err := requireSweepReconciliationRow(result); err != nil {
			return err
		}
		reconciliation, err := lockSweepBroadcastReconciliation(
			tx,
			lease.CaseID,
			locator,
		)
		if err != nil {
			return err
		}
		state.Reconciliation = &reconciliation
		renewed, err = sweepReconciliationLeaseFromState(state)
		return err
	})
	if err != nil {
		return nil, normalizeSweepReconciliationError(err)
	}
	return &renewed, nil
}

// RetrySweepReconciliation records only a bounded, secret-free
// classification. The final allowed attempt escalates instead of creating an
// unclaimable retry row.
func (s *ExecutionStore) RetrySweepReconciliation(
	ctx context.Context,
	lease SweepReconciliationLease,
	delay time.Duration,
	safeErrorCode string,
) (SweepReconciliationOutcome, error) {
	if s == nil || s.db == nil || ctx == nil ||
		!validSweepReconciliationLease(lease) ||
		!validSweepReconciliationRetryDelay(delay) ||
		!validSweepBroadcastCode(safeErrorCode) {
		return SweepReconciliationOutcome{},
			ErrInvalidSweepReconciliation
	}
	var outcome SweepReconciliationOutcome
	escalated := false
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		locator, err := locateSweepBroadcast(
			tx,
			sweepReconciliationLocatorFromLease(lease),
		)
		if err != nil {
			return err
		}
		state, err := lockSweepBroadcastState(tx, s, locator, false)
		if err != nil {
			return err
		}
		if !sweepReconciliationStateMatchesLease(state, lease) ||
			verifySweepBroadcastEvidence(state) != nil {
			return ErrSweepReconciliationConflict
		}
		reconciliation := *state.Reconciliation
		if replay, ok := sweepReconciliationFinishedReplay(
			state,
			reconciliation,
			safeErrorCode,
		); ok {
			outcome = replay
			escalated = replay.Kind == SweepReconciliationAttentionNoSend
			return nil
		}
		if reconciliation.Status != "running" ||
			reconciliation.LeaseOwner == nil ||
			*reconciliation.LeaseOwner != lease.Owner ||
			reconciliation.LeaseFence != lease.FencingToken {
			return ErrSweepReconciliationLeaseLost
		}
		if currentFenceSweepAttempt(state.Attempts, reconciliation) != nil {
			return ErrSweepReconciliationConflict
		}
		outcome, escalated, err = finishRunningSweepReconciliation(
			tx,
			reconciliation,
			delay,
			safeErrorCode,
		)
		return err
	})
	if err != nil {
		return SweepReconciliationOutcome{},
			normalizeSweepReconciliationError(err)
	}
	if escalated {
		return outcome, ErrSweepReconciliationEscalated
	}
	return outcome, nil
}

func currentFenceSweepAttempt(
	attempts []sweepBroadcastAttemptRow,
	reconciliation sweepBroadcastReconciliationRow,
) *sweepBroadcastAttemptRow {
	for index := range attempts {
		attempt := &attempts[index]
		if attempt.ReconciliationID != nil &&
			attempt.ReconciliationFence != nil &&
			*attempt.ReconciliationID == reconciliation.ID &&
			*attempt.ReconciliationFence == reconciliation.LeaseFence {
			return attempt
		}
	}
	return nil
}

func finishRunningSweepReconciliation(
	tx *gorm.DB,
	reconciliation sweepBroadcastReconciliationRow,
	delay time.Duration,
	safeCode string,
) (SweepReconciliationOutcome, bool, error) {
	outcome := SweepReconciliationOutcome{
		CaseID: reconciliation.ID,
		Code:   safeCode,
	}
	if reconciliation.AttemptCount >= reconciliation.MaxAttempts {
		if err := requestSweepReconciliationAttention(
			tx,
			reconciliation,
			safeCode,
			sweepReconciliationExhaustedCode,
		); err != nil {
			return SweepReconciliationOutcome{}, false, err
		}
		outcome.Kind = SweepReconciliationAttentionNoSend
		return outcome, true, nil
	}
	result := tx.Exec(`
		UPDATE evm_sweep_reconciliation_cases
		   SET status = 'retry',
		       next_attempt_at =
		           clock_timestamp() + (? * INTERVAL '1 microsecond'),
		       lease_owner = NULL, lease_acquired_at = NULL,
		       lease_expires_at = NULL,
		       last_safe_error_code = ?, last_error_at = clock_timestamp(),
		       updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'running'
		   AND lease_owner = ? AND lease_fencing_token = ?
	`, delay.Microseconds(), safeCode, reconciliation.ID,
		*reconciliation.LeaseOwner, reconciliation.LeaseFence)
	if err := requireSweepReconciliationRow(result); err != nil {
		return SweepReconciliationOutcome{}, false, err
	}
	outcome.Kind = SweepReconciliationRetryNoSend
	return outcome, false, nil
}

func sweepReconciliationFinishedReplay(
	state sweepBroadcastState,
	reconciliation sweepBroadcastReconciliationRow,
	safeCode string,
) (SweepReconciliationOutcome, bool) {
	outcome := SweepReconciliationOutcome{
		CaseID: reconciliation.ID,
		TxHash: state.Intent.TxHash,
		Code:   safeCode,
	}
	if reconciliation.Status == "retry" &&
		reconciliation.LeaseOwner == nil &&
		reconciliation.LastSafeCode != nil &&
		*reconciliation.LastSafeCode == safeCode {
		outcome.Kind = SweepReconciliationRetryNoSend
		return outcome, true
	}
	if reconciliation.Status == "operator_attention" &&
		reconciliation.LeaseOwner == nil &&
		reconciliation.LastSafeCode != nil &&
		*reconciliation.LastSafeCode == safeCode {
		outcome.Kind = SweepReconciliationAttentionNoSend
		return outcome, true
	}
	return SweepReconciliationOutcome{}, false
}

func normalizeSweepReconciliationError(err error) error {
	if err == nil {
		return nil
	}
	for _, sentinel := range []error{
		context.Canceled,
		context.DeadlineExceeded,
		ErrNoSweepReconciliation,
		ErrSweepReconciliationLeaseLost,
		ErrSweepReconciliationConflict,
		ErrSweepReconciliationEscalated,
		ErrSweepReconciliationUnavailable,
		ErrInvalidSweepReconciliation,
	} {
		if errors.Is(err, sentinel) {
			return sentinel
		}
	}
	switch normalized := normalizeExecutionError(err); normalized {
	case ErrExecutionLeaseLost:
		return ErrSweepReconciliationLeaseLost
	case ErrExecutionUnavailable, ErrPolicyUnavailable, ErrCheckpointUnavailable:
		return ErrSweepReconciliationUnavailable
	default:
		return ErrSweepReconciliationConflict
	}
}

type sweepReconciliationDecision uint8

const (
	sweepReconciliationDecisionInvalid sweepReconciliationDecision = iota
	sweepReconciliationDecisionResolve
	sweepReconciliationDecisionAttention
	sweepReconciliationDecisionRetry
	sweepReconciliationDecisionRebroadcast
)

func classifySweepReconciliationObservation(
	expectedHash string,
	expectedBytes []byte,
	signedNonce uint64,
	observation SweepReconciliationObservation,
) (sweepReconciliationDecision, string) {
	if !canonicalSweepTransactionHash(expectedHash) ||
		len(expectedBytes) == 0 ||
		!validSweepReconciliationObservation(observation) {
		return sweepReconciliationDecisionInvalid, ""
	}
	if observation.Kind == SweepReconciliationFound {
		if observation.TxHash == expectedHash &&
			bytes.Equal(observation.transactionBytes, expectedBytes) {
			return sweepReconciliationDecisionResolve,
				sweepReconciliationObservedResolution
		}
		return sweepReconciliationDecisionAttention,
			sweepReconciliationBytesMismatchCode
	}
	if observation.PendingNonce == signedNonce {
		return sweepReconciliationDecisionRebroadcast, ""
	}
	if observation.PendingNonce > signedNonce {
		return sweepReconciliationDecisionRetry,
			sweepReconciliationNonceAheadCode
	}
	return sweepReconciliationDecisionRetry,
		sweepReconciliationNonceBehindCode
}

func validSweepReconciliationOwner(owner string) bool {
	if owner == "" || owner != strings.TrimSpace(owner) || len(owner) > 255 {
		return false
	}
	for index, character := range owner {
		if (character >= 'a' && character <= 'z') ||
			(character >= 'A' && character <= 'Z') ||
			(character >= '0' && character <= '9') ||
			(index > 0 && (character == '.' || character == '_' || character == '-')) {
			continue
		}
		return false
	}
	return true
}

func validSweepReconciliationLeaseDuration(duration time.Duration) bool {
	return duration.Microseconds() > 0 &&
		duration <= maxSweepReconciliationLeaseDuration
}

func validSweepReconciliationRetryDelay(delay time.Duration) bool {
	return delay >= 0 &&
		(delay == 0 || delay.Microseconds() > 0) &&
		delay <= maxSweepReconciliationRetryDelay
}

func validSweepReconciliationLease(lease SweepReconciliationLease) bool {
	return lease.CaseID != uuid.Nil &&
		lease.SessionID != uuid.Nil &&
		lease.ItemID != uuid.Nil &&
		lease.ExecutionID != uuid.Nil &&
		lease.ProjectID != uuid.Nil &&
		lease.BlockchainID != uuid.Nil &&
		lease.ChainAssetID != uuid.Nil &&
		lease.NonceStateID != uuid.Nil &&
		lease.NonceAllocationID != uuid.Nil &&
		lease.SignedTransactionIntentID != uuid.Nil &&
		lease.OriginalBroadcastAttemptID != uuid.Nil &&
		lease.OriginalBroadcastAttemptToken != uuid.Nil &&
		canonicalLowerSweepAddress(lease.SourceAddress) &&
		canonicalSweepTransactionHash(lease.TxHash) &&
		validObservationProvider(lease.ProviderID) &&
		validSweepReconciliationOwner(lease.Owner) &&
		lease.FencingToken > 0 &&
		lease.AttemptCount > 0 &&
		lease.MaxAttempts > 0 &&
		lease.AttemptCount <= lease.MaxAttempts &&
		!lease.AcquiredAt.IsZero() &&
		lease.ExpiresAt.After(lease.AcquiredAt)
}

func validSweepReconciliationObservation(
	observation SweepReconciliationObservation,
) bool {
	if !validObservationProvider(observation.ProviderID) {
		return false
	}
	switch observation.Kind {
	case SweepReconciliationFound:
		return canonicalSweepTransactionHash(observation.TxHash) &&
			len(observation.transactionBytes) > 0 &&
			len(observation.transactionBytes) <= 1<<20 &&
			observation.PendingNonce == 0
	case SweepReconciliationNotFound:
		return observation.TxHash == "" && len(observation.transactionBytes) == 0
	default:
		return false
	}
}

func validSweepRebroadcastAuthorization(
	authorization SweepRebroadcastAuthorization,
) bool {
	return authorization.CaseID != uuid.Nil &&
		authorization.SessionID != uuid.Nil &&
		authorization.ItemID != uuid.Nil &&
		authorization.ExecutionID != uuid.Nil &&
		authorization.ProjectID != uuid.Nil &&
		authorization.BlockchainID != uuid.Nil &&
		authorization.ChainAssetID != uuid.Nil &&
		authorization.NonceStateID != uuid.Nil &&
		authorization.NonceAllocationID != uuid.Nil &&
		authorization.SignedTransactionIntentID != uuid.Nil &&
		authorization.BroadcastAttemptID != uuid.Nil &&
		authorization.BroadcastAttemptToken != uuid.Nil &&
		canonicalLowerSweepAddress(authorization.SourceAddress) &&
		canonicalSweepTransactionHash(authorization.TxHash) &&
		validObservationProvider(authorization.ProviderID) &&
		validSweepReconciliationOwner(authorization.Owner) &&
		authorization.ReconciliationFence > 0 &&
		authorization.AttemptNumber > 1
}

// canonicalSweepTransactionHash reports whether a value is a sweep transaction
// hash in this deployment's ONE spelling: 0x-prefixed lowercase hex.
//
// # Two lengths, and the second is not a relaxation
//
// 66 characters is a 32-byte identifier — an EVM transaction hash, a Tron
// transaction id. 130 is a 64-byte one, which is what identifies a SOLANA
// transaction: its FIRST SIGNATURE. Migration 86 widened exactly the three
// tx_hash CHECKs for that and deliberately left every BLOCK hash at 32 bytes,
// and this gate is the Go half of the same decision — without it a Solana
// consolidation signs, persists, and is then refused by
// validInitialBroadcastAttempt before any node call, reported as an invalid
// broadcast rather than as a hash this function does not recognise.
//
// The two lengths are stated as an explicit set rather than as a range, so a
// value of any other length is refused rather than accepted for being "between"
// them. Nothing in this system has a 48-byte transaction id, and a hash that
// length would be a truncation.
func canonicalSweepTransactionHash(value string) bool {
	if (len(value) != 66 && len(value) != 130) ||
		!strings.HasPrefix(value, "0x") ||
		value != strings.ToLower(value) {
		return false
	}
	for _, character := range value[2:] {
		if (character < '0' || character > '9') &&
			(character < 'a' || character > 'f') {
			return false
		}
	}
	return true
}
