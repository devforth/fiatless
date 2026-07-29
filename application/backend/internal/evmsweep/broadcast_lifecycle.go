package evmsweep

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"fiatless/internal/evmoutbound"
	"fiatless/internal/models"
	"fiatless/internal/tronoutbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	sweepBroadcastPersistenceTimeout = 5 * time.Second

	sweepBroadcastPreparedContext  = `{"exact_persisted_bytes":true,"phase":"prepared_no_send"}`
	sweepBroadcastAcceptedContext  = `{"exact_persisted_bytes":true,"network_send_attempted":true,"phase":"accepted"}`
	sweepBroadcastRejectedContext  = `{"exact_persisted_bytes":true,"network_send_attempted":false,"phase":"rejected"}`
	sweepBroadcastAmbiguousContext = `{"exact_persisted_bytes":true,"phase":"ambiguous","send_outcome":"unknown"}`

	sweepBroadcastAuthorizationRejectedCode = "initial_authorization_rejected"
	sweepBroadcastSendFailedCode            = "initial_send_failed"
	sweepBroadcastHashMismatchCode          = "provider_hash_mismatch"
	sweepBroadcastCommitUnknownCode         = "initial_commit_unknown"
	sweepBroadcastExpiredCode               = "prepared_attempt_expired"
	sweepBroadcastEvidenceInvalidCode       = "prepared_evidence_invalid"
)

var (
	ErrInvalidInitialBroadcast  = errors.New("invalid initial EVM sweep broadcast")
	ErrInitialBroadcastConflict = errors.New(
		"initial EVM sweep broadcast conflicts with persisted evidence",
	)
	ErrInitialBroadcastRejected = errors.New(
		"initial EVM sweep broadcast was durably rejected before send",
	)
	ErrInitialBroadcastAmbiguous = errors.New(
		"initial EVM sweep broadcast outcome requires reconciliation",
	)
	ErrInitialBroadcastUnavailable = errors.New(
		"initial EVM sweep broadcast is temporarily unavailable",
	)
	ErrInitialBroadcastRecovery = errors.New(
		"recover expired initial EVM sweep broadcast failed",
	)
)

// InitialBroadcastCallback receives a defensive copy of the exact persisted
// transaction bytes while the final database authorization locks remain held.
// Implementations must obey the supplied deadline and return only the provider
// transaction hash; provider errors are deliberately not persisted or exposed.
type InitialBroadcastCallback func(context.Context, []byte) (string, error)

// BroadcastInitial is the only initial-send boundary. It re-proves current
// authority, canonical freshness, the exact active fee hold, account solvency,
// shared nonce ownership, immutable signed bytes, and the live execution fence
// in one transaction. The bounded callback runs while those locks remain held.
//
// A callback error or hash mismatch is always ambiguous. A pre-callback
// authorization failure is separately recorded as a proven no-send rejection
// when the cleanup transaction can re-lock the exact evidence. Signed bytes are
// never rebuilt or re-signed, and this method does not poll receipts, settle
// fees, release holds, or post accounting entries.
func (s *ExecutionStore) BroadcastInitial(
	ctx context.Context,
	prepared PreparedSweepAttempt,
	leaseDuration time.Duration,
	callbackTimeout time.Duration,
	callback InitialBroadcastCallback,
) error {
	if s == nil || s.db == nil || ctx == nil || callback == nil ||
		!validInitialBroadcastAttempt(prepared) ||
		!validInitialBroadcastBudget(leaseDuration, callbackTimeout) {
		return ErrInvalidInitialBroadcast
	}

	callbackEntered := false
	outcome := ""
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		locator, err := locateSweepBroadcast(
			tx, sweepBroadcastLocatorFromPrepared(prepared),
		)
		if err != nil {
			return err
		}
		requireCurrentAuthority := locator.AttemptStatus == "started"
		state, err := lockSweepBroadcastState(
			tx, s, locator, requireCurrentAuthority,
		)
		if err != nil {
			return err
		}
		if err := state.matchesPrepared(prepared); err != nil {
			return err
		}
		switch state.Attempt.Status {
		case "accepted":
			if err := verifySweepBroadcastTerminalReplay(state); err != nil {
				return err
			}
			outcome = "accepted"
			return nil
		case "rejected":
			if err := verifySweepBroadcastTerminalReplay(state); err != nil {
				return err
			}
			outcome = "rejected"
			return nil
		case "ambiguous":
			if err := verifySweepBroadcastTerminalReplay(state); err != nil {
				return err
			}
			outcome = "ambiguous"
			return nil
		case "started":
		default:
			return ErrInitialBroadcastConflict
		}
		if !state.initialReady() {
			return ErrInitialBroadcastConflict
		}
		if err := reproveCurrentSweepBroadcast(tx, &state); err != nil {
			return err
		}
		if err := renewInitialBroadcastLease(tx, &state, leaseDuration); err != nil {
			return err
		}

		callbackContext, cancel := context.WithTimeout(ctx, callbackTimeout)
		callbackEntered = true
		providerHash, callbackErr := callback(
			callbackContext,
			bytes.Clone(state.Intent.WireBytes),
		)
		cancel()

		now, err := sweepBroadcastDatabaseTime(tx)
		if err != nil {
			return err
		}
		switch {
		case callbackErr != nil:
			if err := persistInitialBroadcastReconciliation(
				tx, state, "ambiguous", sweepBroadcastSendFailedCode, true, now,
			); err != nil {
				return err
			}
			outcome = "ambiguous"
		case !canonicalSweepTransactionHash(providerHash) ||
			providerHash != state.Intent.TxHash:
			if err := persistInitialBroadcastReconciliation(
				tx, state, "ambiguous", sweepBroadcastHashMismatchCode, true, now,
			); err != nil {
				return err
			}
			outcome = "ambiguous"
		default:
			if err := persistInitialBroadcastAccepted(
				tx, state, providerHash, now,
			); err != nil {
				return err
			}
			outcome = "accepted"
		}
		return nil
	})
	if err == nil {
		return initialBroadcastOutcomeError(outcome)
	}

	cleanupContext, cancel := context.WithTimeout(
		context.WithoutCancel(ctx),
		sweepBroadcastPersistenceTimeout,
	)
	defer cancel()
	if callbackEntered {
		cleanupOutcome, cleanupErr := s.cleanupInitialBroadcast(
			cleanupContext,
			prepared,
			"ambiguous",
			sweepBroadcastCommitUnknownCode,
			true,
		)
		if cleanupErr != nil {
			return normalizeInitialBroadcastError(cleanupErr)
		}
		return initialBroadcastOutcomeError(cleanupOutcome)
	}

	cleanupOutcome, cleanupErr := s.cleanupInitialBroadcast(
		cleanupContext,
		prepared,
		"rejected",
		sweepBroadcastAuthorizationRejectedCode,
		false,
	)
	if cleanupErr == nil {
		return initialBroadcastOutcomeError(cleanupOutcome)
	}
	return normalizeInitialBroadcastError(err)
}

// RecoverExpiredInitialBroadcastForNetworks moves one expired, durable started
// attempt into reconciliation without making a network request. It is a no-op
// when no matching attempt exists. The original wire bytes and nonce remain
// immutable and active.
func (s *ExecutionStore) RecoverExpiredInitialBroadcastForNetworks(
	ctx context.Context,
	recoveredBy string,
	networkIDs []uuid.UUID,
) error {
	recoveredBy = strings.TrimSpace(recoveredBy)
	allowed, err := normalizeExecutionNetworks(networkIDs)
	if s == nil || s.db == nil || ctx == nil || err != nil ||
		!validSweepBroadcastActor(recoveredBy) {
		return ErrInitialBroadcastRecovery
	}

	locator, found, err := findExpiredInitialBroadcast(
		s.db.WithContext(ctx), allowed,
	)
	if err != nil {
		return ErrInitialBroadcastUnavailable
	}
	if !found {
		return nil
	}

	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		located, err := locateSweepBroadcast(tx, locator)
		if err != nil {
			return err
		}
		state, err := lockSweepBroadcastState(tx, s, located, false)
		if err != nil {
			return err
		}
		switch state.Attempt.Status {
		case "accepted", "ambiguous", "rejected":
			return verifySweepBroadcastTerminalReplay(state)
		case "started":
		default:
			return ErrInitialBroadcastConflict
		}
		now, err := sweepBroadcastDatabaseTime(tx)
		if err != nil {
			return err
		}
		if !state.expiredInitialReady(now) {
			return ErrInitialBroadcastConflict
		}
		safeCode := sweepBroadcastExpiredCode
		exactBytes := true
		if err := verifySweepBroadcastEvidence(state); err != nil {
			safeCode = sweepBroadcastEvidenceInvalidCode
			exactBytes = false
		}
		return persistInitialBroadcastReconciliationWithActor(
			tx, state, "ambiguous", safeCode, exactBytes, recoveredBy, now,
		)
	})
	if err != nil {
		return normalizeInitialBroadcastRecoveryError(err)
	}
	return nil
}

func (s *ExecutionStore) cleanupInitialBroadcast(
	ctx context.Context,
	prepared PreparedSweepAttempt,
	status string,
	safeCode string,
	sendAttempted bool,
) (string, error) {
	outcome := ""
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		locator, err := locateSweepBroadcast(
			tx, sweepBroadcastLocatorFromPrepared(prepared),
		)
		if err != nil {
			return err
		}
		state, err := lockSweepBroadcastState(tx, s, locator, false)
		if err != nil {
			return err
		}
		if err := state.matchesPrepared(prepared); err != nil {
			return err
		}
		switch state.Attempt.Status {
		case "accepted", "rejected", "ambiguous":
			if err := verifySweepBroadcastTerminalReplay(state); err != nil {
				return err
			}
			outcome = state.Attempt.Status
			return nil
		case "started":
		default:
			return ErrInitialBroadcastConflict
		}
		if !state.structurallyReady() {
			return ErrInitialBroadcastConflict
		}
		if err := verifySweepBroadcastEvidence(state); err != nil {
			return err
		}
		now, err := sweepBroadcastDatabaseTime(tx)
		if err != nil {
			return err
		}
		if err := persistInitialBroadcastReconciliation(
			tx, state, status, safeCode, sendAttempted, now,
		); err != nil {
			return err
		}
		outcome = status
		return nil
	})
	return outcome, err
}

type sweepBroadcastLocator struct {
	ExecutionID      uuid.UUID
	ItemID           uuid.UUID
	SessionID        uuid.UUID
	ProjectID        uuid.UUID
	BlockchainID     uuid.UUID
	ChainAssetID     uuid.UUID
	NonceStateID     uuid.UUID
	AllocationID     uuid.UUID
	IntentID         uuid.UUID
	AttemptID        uuid.UUID
	AttemptToken     uuid.UUID
	ReconciliationID uuid.UUID
	AttemptStatus    string
}

func sweepBroadcastLocatorFromPrepared(
	prepared PreparedSweepAttempt,
) sweepBroadcastLocator {
	return sweepBroadcastLocator{
		ExecutionID:  prepared.ExecutionID,
		NonceStateID: prepared.NonceStateID,
		AllocationID: prepared.NonceAllocationID,
		IntentID:     prepared.SignedIntentID,
		AttemptID:    prepared.BroadcastAttemptID,
		AttemptToken: prepared.BroadcastAttemptToken,
	}
}

func locateSweepBroadcast(
	tx *gorm.DB,
	expected sweepBroadcastLocator,
) (sweepBroadcastLocator, error) {
	if tx == nil || expected.AttemptID == uuid.Nil ||
		expected.AttemptToken == uuid.Nil {
		return sweepBroadcastLocator{}, ErrInitialBroadcastConflict
	}
	var located sweepBroadcastLocator
	result := tx.Raw(`
		SELECT execution.id AS execution_id,
		       execution.evm_sweep_item_id AS item_id,
		       execution.session_id,
		       execution.project_id,
		       execution.blockchain_id,
		       execution.chain_asset_id,
		       allocation.nonce_state_id,
		       allocation.id AS allocation_id,
		       intent.id AS intent_id,
		       attempt.id AS attempt_id,
		       attempt.attempt_token,
		       COALESCE(
		           attempt.reconciliation_case_id,
		           (
		               SELECT reconciliation.id
		                 FROM evm_sweep_reconciliation_cases AS reconciliation
		                WHERE reconciliation.broadcast_attempt_id = attempt.id
		                ORDER BY reconciliation.generation, reconciliation.id
		                LIMIT 1
		           )
		       ) AS reconciliation_id,
		       attempt.status AS attempt_status
		  FROM evm_sweep_broadcast_attempts AS attempt
		  JOIN evm_sweep_signed_transaction_intents AS intent
		    ON intent.id = attempt.signed_transaction_intent_id
		   AND intent.evm_sweep_leg_execution_id =
		       attempt.evm_sweep_leg_execution_id
		   AND intent.blockchain_id = attempt.blockchain_id
		  JOIN evm_sweep_nonce_allocations AS allocation
		    ON allocation.id = intent.evm_sweep_nonce_allocation_id
		   AND allocation.evm_sweep_leg_execution_id =
		       intent.evm_sweep_leg_execution_id
		   AND allocation.blockchain_id = intent.blockchain_id
		  JOIN evm_sweep_leg_executions AS execution
		    ON execution.id = intent.evm_sweep_leg_execution_id
		   AND execution.blockchain_id = intent.blockchain_id
		 WHERE attempt.id = ? AND attempt.attempt_token = ?
	`, expected.AttemptID, expected.AttemptToken).Scan(&located)
	if result.Error != nil {
		return sweepBroadcastLocator{},
			fmt.Errorf("locate initial EVM sweep broadcast: %w", result.Error)
	}
	if result.RowsAffected != 1 || !located.valid() ||
		!located.matchesNonzero(expected) {
		return sweepBroadcastLocator{}, ErrInitialBroadcastConflict
	}
	return located, nil
}

func (locator sweepBroadcastLocator) valid() bool {
	return locator.ExecutionID != uuid.Nil && locator.ItemID != uuid.Nil &&
		locator.SessionID != uuid.Nil && locator.ProjectID != uuid.Nil &&
		locator.BlockchainID != uuid.Nil && locator.ChainAssetID != uuid.Nil &&
		locator.NonceStateID != uuid.Nil && locator.AllocationID != uuid.Nil &&
		locator.IntentID != uuid.Nil && locator.AttemptID != uuid.Nil &&
		locator.AttemptToken != uuid.Nil && locator.AttemptStatus != ""
}

func (locator sweepBroadcastLocator) matchesNonzero(
	expected sweepBroadcastLocator,
) bool {
	pairs := [][2]uuid.UUID{
		{locator.ExecutionID, expected.ExecutionID},
		{locator.ItemID, expected.ItemID},
		{locator.SessionID, expected.SessionID},
		{locator.ProjectID, expected.ProjectID},
		{locator.BlockchainID, expected.BlockchainID},
		{locator.ChainAssetID, expected.ChainAssetID},
		{locator.NonceStateID, expected.NonceStateID},
		{locator.AllocationID, expected.AllocationID},
		{locator.IntentID, expected.IntentID},
		{locator.AttemptID, expected.AttemptID},
		{locator.AttemptToken, expected.AttemptToken},
		{locator.ReconciliationID, expected.ReconciliationID},
	}
	for _, pair := range pairs {
		if pair[1] != uuid.Nil && pair[0] != pair[1] {
			return false
		}
	}
	// Status is mutable lifecycle evidence. Identity locators may be selected
	// before another owner commits a terminal transition, so the locked row,
	// not the advisory locator status, decides replay versus transition.
	return true
}

type sweepBroadcastNonceStateRow struct {
	ID           uuid.UUID `gorm:"column:id"`
	BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
	Address      string    `gorm:"column:address"`
	NextNonce    string    `gorm:"column:next_nonce"`
	Version      int64     `gorm:"column:version"`
}

type sweepBroadcastAllocationRow struct {
	ID              uuid.UUID  `gorm:"column:id"`
	NonceStateID    uuid.UUID  `gorm:"column:nonce_state_id"`
	BlockchainID    uuid.UUID  `gorm:"column:blockchain_id"`
	Address         string     `gorm:"column:address"`
	ExecutionID     uuid.UUID  `gorm:"column:execution_id"`
	ExecutionFence  int64      `gorm:"column:execution_fence"`
	Generation      int64      `gorm:"column:generation"`
	Nonce           string     `gorm:"column:nonce"`
	AllocationFence int64      `gorm:"column:allocation_fence"`
	AllocatedBy     string     `gorm:"column:allocated_by"`
	Status          string     `gorm:"column:status"`
	SignedAt        *time.Time `gorm:"column:signed_at"`
	BroadcastAt     *time.Time `gorm:"column:broadcast_at"`
	TerminalAt      *time.Time `gorm:"column:terminal_at"`
}

type sweepBroadcastIntentRow struct {
	ID               uuid.UUID                    `gorm:"column:id"`
	ExecutionID      uuid.UUID                    `gorm:"column:execution_id"`
	AllocationID     uuid.UUID                    `gorm:"column:allocation_id"`
	ItemID           uuid.UUID                    `gorm:"column:item_id"`
	BlockchainID     uuid.UUID                    `gorm:"column:blockchain_id"`
	Generation       int64                        `gorm:"column:generation"`
	ExecutionFence   int64                        `gorm:"column:execution_fence"`
	Protocol         string                       `gorm:"column:protocol"`
	ProtocolJSON     string                       `gorm:"column:protocol_json"`
	TxHash           string                       `gorm:"column:tx_hash"`
	WireBytes        []byte                       `gorm:"column:wire_bytes"`
	Digest           []byte                       `gorm:"column:digest"`
	Serializer       string                       `gorm:"column:serializer"`
	KeyReference     string                       `gorm:"column:key_reference"`
	KeyVersion       string                       `gorm:"column:key_version"`
	SignedBy         string                       `gorm:"column:signed_by"`
	SignedAt         time.Time                    `gorm:"column:signed_at"`
	CreatedAt        time.Time                    `gorm:"column:created_at"`
	ProtocolIdentity evmoutbound.ProtocolIdentity `gorm:"-"`
	// TronRefBlockNumber comes from the sidecar and is NULL on an EVM intent. It
	// is here because Tron's signed body carries only the low two bytes of the
	// height, so the verifier cannot re-derive the number and must be handed it.
	TronRefBlockNumber *int64 `gorm:"column:tron_ref_block_number"`
	// NonEVMIdentity is the identity document as a map, for the protocols whose
	// document does not fit evmoutbound.ProtocolIdentity. Tron and Solana share
	// this field rather than each owning one: two fields for one fact is how the
	// two decoders end up disagreeing about which is populated.
	NonEVMIdentity map[string]any `gorm:"-"`
	// The Solana sidecar's replay fence. The blockhash is in the signed bytes and
	// is read back from them; the HORIZON is not — a Solana message says nothing
	// about when its blockhash stops being accepted — so the typed column is the
	// only place that number exists, exactly as ref_block_number is for Tron.
	SolanaBlockhash *string `gorm:"column:solana_recent_blockhash"`
	SolanaHorizon   *int64  `gorm:"column:solana_last_valid_block_height"`
	SolanaFeePayer  *string `gorm:"column:solana_fee_payer_address"`
	// The XRPL sidecar's replay fence. NEITHER value is recoverable from the
	// signed bytes without an XRPL binary decoder this deployment does not have,
	// so the typed columns are the only place they exist as integers — and the
	// account sequence is what makes two signings mutually exclusive while the
	// last ledger sequence is what makes a non-inclusion provable.
	XRPLSource     *string `gorm:"column:xrpl_source_address"`
	XRPLSequence   *int64  `gorm:"column:xrpl_account_sequence"`
	XRPLLastLedger *int64  `gorm:"column:xrpl_last_ledger_sequence"`
}

type sweepBroadcastAttemptRow struct {
	ID                  uuid.UUID  `gorm:"column:id"`
	IntentID            uuid.UUID  `gorm:"column:intent_id"`
	ExecutionID         uuid.UUID  `gorm:"column:execution_id"`
	BlockchainID        uuid.UUID  `gorm:"column:blockchain_id"`
	AttemptNumber       int        `gorm:"column:attempt_number"`
	AttemptToken        uuid.UUID  `gorm:"column:attempt_token"`
	ExecutionFence      int64      `gorm:"column:execution_fence"`
	ReconciliationID    *uuid.UUID `gorm:"column:reconciliation_id"`
	ReconciliationFence *int64     `gorm:"column:reconciliation_fence"`
	Provider            string     `gorm:"column:provider"`
	WorkerID            string     `gorm:"column:worker_id"`
	Status              string     `gorm:"column:status"`
	PreparedContext     bool       `gorm:"column:prepared_context"`
	AcceptedContext     bool       `gorm:"column:accepted_context"`
	RejectedContext     bool       `gorm:"column:rejected_context"`
	AmbiguousContext    bool       `gorm:"column:ambiguous_context"`
	ProviderReference   *string    `gorm:"column:provider_reference"`
	SafeErrorCode       *string    `gorm:"column:safe_error_code"`
	StartedAt           time.Time  `gorm:"column:started_at"`
	CompletedAt         *time.Time `gorm:"column:completed_at"`
	CreatedAt           time.Time  `gorm:"column:created_at"`
	UpdatedAt           time.Time  `gorm:"column:updated_at"`
}

type sweepBroadcastReconciliationRow struct {
	ID                   uuid.UUID  `gorm:"column:id"`
	ProjectID            uuid.UUID  `gorm:"column:project_id"`
	BlockchainID         uuid.UUID  `gorm:"column:blockchain_id"`
	ExecutionID          uuid.UUID  `gorm:"column:execution_id"`
	IntentID             uuid.UUID  `gorm:"column:intent_id"`
	AttemptID            uuid.UUID  `gorm:"column:attempt_id"`
	Generation           int64      `gorm:"column:generation"`
	ReasonCode           string     `gorm:"column:reason_code"`
	Status               string     `gorm:"column:status"`
	AttemptCount         int        `gorm:"column:attempt_count"`
	MaxAttempts          int        `gorm:"column:max_attempts"`
	NextAttemptAt        *time.Time `gorm:"column:next_attempt_at"`
	LastAttemptAt        *time.Time `gorm:"column:last_attempt_at"`
	LeaseOwner           *string    `gorm:"column:lease_owner"`
	LeaseAcquiredAt      *time.Time `gorm:"column:lease_acquired_at"`
	LeaseExpiresAt       *time.Time `gorm:"column:lease_expires_at"`
	LeaseFence           int64      `gorm:"column:lease_fence"`
	LastSafeCode         *string    `gorm:"column:last_safe_code"`
	LastErrorAt          *time.Time `gorm:"column:last_error_at"`
	AttentionReasonCode  *string    `gorm:"column:attention_reason_code"`
	AttentionRequestedAt *time.Time `gorm:"column:attention_requested_at"`
	ResolutionCode       *string    `gorm:"column:resolution_code"`
	ResolutionActorID    *string    `gorm:"column:resolution_actor_id"`
	ResolvedAt           *time.Time `gorm:"column:resolved_at"`
	CreatedBy            string     `gorm:"column:created_by"`
	CreatedAt            time.Time  `gorm:"column:created_at"`
	UpdatedAt            time.Time  `gorm:"column:updated_at"`
}

type sweepBroadcastAccountRow struct {
	ID           uuid.UUID `gorm:"column:id"`
	ProjectID    uuid.UUID `gorm:"column:project_id"`
	BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
	ChainAssetID uuid.UUID `gorm:"column:chain_asset_id"`
	Status       string    `gorm:"column:status"`
}

// sweepBroadcastState is the single shared, locked evidence shape used by the
// initial sender and reconciliation. It intentionally contains only public
// transaction evidence; String/JSON formatting is never provided for it.
type sweepBroadcastState struct {
	Locator        sweepBroadcastLocator
	Session        reservationSessionRow
	Item           lockedExecutionItem
	Execution      preparationExecutionRow
	Policy         AssetPolicy
	Reference      nativeObservationReference
	ReferenceBlock nativeObservationBlock
	Evidence       executionPlanEvidence
	Custody        executionCustodyRow
	NonceState     sweepBroadcastNonceStateRow
	Allocation     sweepBroadcastAllocationRow
	Intent         sweepBroadcastIntentRow
	Attempts       []sweepBroadcastAttemptRow
	Attempt        sweepBroadcastAttemptRow
	Reconciliation *sweepBroadcastReconciliationRow
	Account        sweepBroadcastAccountRow
}

// lockSweepBroadcastState follows the shared money-path order:
// session -> item -> all executions -> authority/checkpoint -> hold/plan ->
// custody -> address lane -> reconciliation -> nonce state/allocation ->
// signed intent -> attempts -> project account.
func lockSweepBroadcastState(
	tx *gorm.DB,
	store *ExecutionStore,
	locator sweepBroadcastLocator,
	requireCurrentAuthority bool,
) (sweepBroadcastState, error) {
	if tx == nil || store == nil || !locator.valid() {
		return sweepBroadcastState{}, ErrInitialBroadcastConflict
	}
	state := sweepBroadcastState{Locator: locator}
	session, err := lockReservationSessionForItem(tx, locator.ItemID)
	if err != nil {
		return sweepBroadcastState{}, err
	}
	if session.SessionID != locator.SessionID ||
		session.ProjectID != locator.ProjectID ||
		session.BlockchainID != locator.BlockchainID ||
		session.ChainAssetID != locator.ChainAssetID ||
		session.Status != models.EVMSweepSessionStatusPlanned {
		return sweepBroadcastState{}, ErrInitialBroadcastConflict
	}
	state.Session = session

	item, err := lockPreparationItem(tx, session, locator.ItemID)
	if err != nil {
		return sweepBroadcastState{}, err
	}
	state.Item = item
	executions, err := lockPreparationExecutions(tx, item.ItemID)
	if err != nil {
		return sweepBroadcastState{}, err
	}
	for _, execution := range executions {
		if execution.ExecutionID == locator.ExecutionID {
			state.Execution = execution
			break
		}
	}
	if state.Execution.ExecutionID == uuid.Nil {
		return sweepBroadcastState{}, ErrInitialBroadcastConflict
	}

	if requireCurrentAuthority {
		policy, err := lockExecutionAuthority(tx, store.policies, session)
		if err != nil {
			return sweepBroadcastState{}, err
		}
		state.Policy = policy
		reference, block, err := lockNativeObservationReference(
			tx, session.planningSession(),
		)
		if err != nil {
			return sweepBroadcastState{}, err
		}
		state.Reference, state.ReferenceBlock = reference, block
	}

	evidence, err := lockPreparationPlan(tx, session, item)
	if err != nil {
		return sweepBroadcastState{}, err
	}
	state.Evidence = evidence
	if !samePreparationExecution(state.Execution, session, item, evidence) {
		return sweepBroadcastState{}, ErrInitialBroadcastConflict
	}
	custody, err := lockExecutionCustody(tx, session, item)
	if err != nil {
		return sweepBroadcastState{}, err
	}
	state.Custody = custody
	if err := lockOwnedPreparationLane(
		tx, locator.BlockchainID, state.Execution.SourceAddress, locator.ItemID,
	); err != nil {
		return sweepBroadcastState{}, err
	}

	if locator.ReconciliationID != uuid.Nil {
		reconciliation, err := lockSweepBroadcastReconciliation(
			tx, locator.ReconciliationID, locator,
		)
		if err != nil {
			return sweepBroadcastState{}, err
		}
		state.Reconciliation = &reconciliation
	}

	nonceState, err := lockSweepBroadcastNonceState(
		tx, locator.NonceStateID, locator.BlockchainID,
		state.Execution.SourceAddress,
	)
	if err != nil {
		return sweepBroadcastState{}, err
	}
	state.NonceState = nonceState
	allocation, err := lockSweepBroadcastAllocation(tx, locator)
	if err != nil {
		return sweepBroadcastState{}, err
	}
	state.Allocation = allocation
	intent, err := lockSweepBroadcastIntent(tx, locator)
	if err != nil {
		return sweepBroadcastState{}, err
	}
	state.Intent = intent
	attempts, err := lockSweepBroadcastAttempts(tx, intent.ID)
	if err != nil {
		return sweepBroadcastState{}, err
	}
	state.Attempts = attempts
	for _, attempt := range attempts {
		if attempt.ID == locator.AttemptID {
			state.Attempt = attempt
			break
		}
	}
	if state.Attempt.ID == uuid.Nil {
		return sweepBroadcastState{}, ErrInitialBroadcastConflict
	}
	account, err := lockSweepBroadcastAccount(
		tx, evidence.feeReservation,
	)
	if err != nil {
		return sweepBroadcastState{}, err
	}
	state.Account = account
	return state, nil
}

func lockSweepBroadcastReconciliation(
	tx *gorm.DB,
	caseID uuid.UUID,
	locator sweepBroadcastLocator,
) (sweepBroadcastReconciliationRow, error) {
	var row sweepBroadcastReconciliationRow
	result := tx.Raw(`
		SELECT id, project_id, blockchain_id,
		       evm_sweep_leg_execution_id AS execution_id,
		       signed_transaction_intent_id AS intent_id,
		       broadcast_attempt_id AS attempt_id,
		       generation, reason_code, status, attempt_count, max_attempts,
		       next_attempt_at, last_attempt_at,
		       lease_owner, lease_acquired_at, lease_expires_at,
		       lease_fencing_token AS lease_fence,
		       last_safe_error_code AS last_safe_code,
		       last_error_at, attention_reason_code, attention_requested_at,
		       resolution_code, resolution_actor_id, resolved_at,
		       created_by, created_at, updated_at
		  FROM evm_sweep_reconciliation_cases
		 WHERE id = ? AND project_id = ? AND blockchain_id = ?
		   AND evm_sweep_leg_execution_id = ?
		   AND signed_transaction_intent_id = ?
		 FOR UPDATE
	`, caseID, locator.ProjectID, locator.BlockchainID,
		locator.ExecutionID, locator.IntentID).Scan(&row)
	if result.Error != nil {
		return sweepBroadcastReconciliationRow{},
			fmt.Errorf("lock EVM sweep broadcast reconciliation: %w", result.Error)
	}
	if result.RowsAffected != 1 || row.ID != caseID {
		return sweepBroadcastReconciliationRow{}, ErrInitialBroadcastConflict
	}
	return row, nil
}

func lockSweepBroadcastNonceState(
	tx *gorm.DB,
	id uuid.UUID,
	blockchainID uuid.UUID,
	address string,
) (sweepBroadcastNonceStateRow, error) {
	var row sweepBroadcastNonceStateRow
	result := tx.Raw(`
		SELECT id, blockchain_id, address,
		       next_nonce::text AS next_nonce, version
		  FROM evm_account_nonce_states
		 WHERE id = ? AND blockchain_id = ? AND address = ?
		 FOR UPDATE
	`, id, blockchainID, address).Scan(&row)
	if result.Error != nil {
		return sweepBroadcastNonceStateRow{},
			fmt.Errorf("lock EVM sweep broadcast nonce state: %w", result.Error)
	}
	if result.RowsAffected != 1 || row.ID != id {
		return sweepBroadcastNonceStateRow{}, ErrInitialBroadcastConflict
	}
	return row, nil
}

func lockSweepBroadcastAllocation(
	tx *gorm.DB,
	locator sweepBroadcastLocator,
) (sweepBroadcastAllocationRow, error) {
	var row sweepBroadcastAllocationRow
	result := tx.Raw(`
		SELECT id, nonce_state_id, blockchain_id, address,
		       evm_sweep_leg_execution_id AS execution_id,
		       execution_fencing_token AS execution_fence,
		       generation, nonce::text AS nonce,
		       allocation_fencing_token AS allocation_fence,
		       allocated_by, status, signed_at, broadcast_at, terminal_at
		  FROM evm_sweep_nonce_allocations
		 WHERE id = ? AND nonce_state_id = ? AND blockchain_id = ?
		   AND evm_sweep_leg_execution_id = ?
		 FOR UPDATE
	`, locator.AllocationID, locator.NonceStateID, locator.BlockchainID,
		locator.ExecutionID).Scan(&row)
	if result.Error != nil {
		return sweepBroadcastAllocationRow{},
			fmt.Errorf("lock EVM sweep broadcast nonce allocation: %w", result.Error)
	}
	if result.RowsAffected != 1 || row.ID != locator.AllocationID {
		return sweepBroadcastAllocationRow{}, ErrInitialBroadcastConflict
	}
	return row, nil
}

func lockSweepBroadcastIntent(
	tx *gorm.DB,
	locator sweepBroadcastLocator,
) (sweepBroadcastIntentRow, error) {
	var row sweepBroadcastIntentRow
	result := tx.Raw(`
		SELECT intent.id, intent.evm_sweep_leg_execution_id AS execution_id,
		       intent.evm_sweep_nonce_allocation_id AS allocation_id,
		       intent.evm_sweep_item_id AS item_id, intent.blockchain_id,
		       intent.signing_generation AS generation,
		       intent.execution_fencing_token AS execution_fence,
		       intent.protocol, intent.protocol_identity::text AS protocol_json,
		       intent.tx_hash, intent.signed_transaction_bytes AS wire_bytes,
		       intent.signed_transaction_sha256 AS digest, intent.serializer,
		       intent.signer_key_reference AS key_reference,
		       intent.signer_key_version AS key_version,
		       intent.signed_by, intent.signed_at, intent.created_at,
		       sidecar.ref_block_number AS tron_ref_block_number,
		       solana_sidecar.recent_blockhash AS solana_recent_blockhash,
		       solana_sidecar.last_valid_block_height AS solana_last_valid_block_height,
		       solana_sidecar.fee_payer_address AS solana_fee_payer_address,
		       xrpl_sidecar.source_address AS xrpl_source_address,
		       xrpl_sidecar.account_sequence AS xrpl_account_sequence,
		       xrpl_sidecar.last_ledger_sequence AS xrpl_last_ledger_sequence
		  FROM evm_sweep_signed_transaction_intents AS intent
		  LEFT JOIN tron_sweep_transaction_intents AS sidecar
		    ON sidecar.signed_transaction_intent_id = intent.id
		   AND sidecar.evm_sweep_leg_execution_id = intent.evm_sweep_leg_execution_id
		   AND sidecar.blockchain_id = intent.blockchain_id
		  LEFT JOIN solana_sweep_transaction_intents AS solana_sidecar
		    ON solana_sidecar.signed_transaction_intent_id = intent.id
		   AND solana_sidecar.evm_sweep_leg_execution_id = intent.evm_sweep_leg_execution_id
		   AND solana_sidecar.blockchain_id = intent.blockchain_id
		  LEFT JOIN xrpl_sweep_transaction_intents AS xrpl_sidecar
		    ON xrpl_sidecar.signed_transaction_intent_id = intent.id
		   AND xrpl_sidecar.evm_sweep_leg_execution_id = intent.evm_sweep_leg_execution_id
		   AND xrpl_sidecar.blockchain_id = intent.blockchain_id
		 WHERE intent.id = ? AND intent.evm_sweep_leg_execution_id = ?
		   AND intent.evm_sweep_nonce_allocation_id = ?
		   AND intent.evm_sweep_item_id = ? AND intent.blockchain_id = ?
		 FOR UPDATE OF intent
	`, locator.IntentID, locator.ExecutionID, locator.AllocationID,
		locator.ItemID, locator.BlockchainID).Scan(&row)
	if result.Error != nil {
		return sweepBroadcastIntentRow{},
			fmt.Errorf("lock immutable EVM sweep signed intent: %w", result.Error)
	}
	if result.RowsAffected != 1 || row.ID != locator.IntentID {
		return sweepBroadcastIntentRow{}, ErrInitialBroadcastConflict
	}
	// The identity decode is protocol-dispatched. The EVM branch keeps
	// DisallowUnknownFields, which is what makes an unexpected key a refusal
	// rather than a silently ignored field -- but a Tron document has entirely
	// different keys, so decoding one into evmoutbound.ProtocolIdentity refused
	// EVERY Tron intent at this lock. That is where the Tron broadcast path was
	// blocked, and it failed as a generic broadcast conflict rather than as a
	// protocol mismatch.
	switch row.Protocol {
	case TronProfile.Namespace:
		if row.TronRefBlockNumber == nil ||
			row.SolanaHorizon != nil || row.XRPLSequence != nil {
			// No sidecar, or a foreign one. The verifier cannot check the reference
			// block, and the expired_unsent exit cannot read an expiration, so this
			// intent has no usable protocol record at all.
			return sweepBroadcastIntentRow{}, ErrInitialBroadcastConflict
		}
		if err := json.Unmarshal(
			[]byte(row.ProtocolJSON), &row.NonEVMIdentity,
		); err != nil {
			return sweepBroadcastIntentRow{}, ErrInitialBroadcastConflict
		}
	case SolanaProfile.Namespace:
		// Both sidecar facts, or none. A Solana intent whose horizon is missing
		// pins no expiry at all, and one carrying a TRON sidecar is two protocols
		// claiming one row.
		if row.SolanaHorizon == nil || row.SolanaBlockhash == nil ||
			row.SolanaFeePayer == nil ||
			row.TronRefBlockNumber != nil || row.XRPLSequence != nil {
			return sweepBroadcastIntentRow{}, ErrInitialBroadcastConflict
		}
		if err := json.Unmarshal(
			[]byte(row.ProtocolJSON), &row.NonEVMIdentity,
		); err != nil {
			return sweepBroadcastIntentRow{}, ErrInitialBroadcastConflict
		}
	case XRPLProfile.Namespace:
		// All three sidecar facts, or none. An XRPL intent missing its sequence
		// pins nothing that makes two signings mutually exclusive, and one missing
		// its last ledger sequence can never be proved absent; one carrying a Tron
		// or Solana sidecar is two protocols claiming one row.
		if row.XRPLSequence == nil || row.XRPLLastLedger == nil ||
			row.XRPLSource == nil ||
			row.TronRefBlockNumber != nil || row.SolanaHorizon != nil {
			return sweepBroadcastIntentRow{}, ErrInitialBroadcastConflict
		}
		if err := json.Unmarshal(
			[]byte(row.ProtocolJSON), &row.NonEVMIdentity,
		); err != nil {
			return sweepBroadcastIntentRow{}, ErrInitialBroadcastConflict
		}
	default:
		if row.TronRefBlockNumber != nil || row.SolanaHorizon != nil ||
			row.XRPLSequence != nil {
			// An EVM intent with a non-EVM sidecar is two protocols claiming one row.
			return sweepBroadcastIntentRow{}, ErrInitialBroadcastConflict
		}
		decoder := json.NewDecoder(strings.NewReader(row.ProtocolJSON))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&row.ProtocolIdentity); err != nil {
			return sweepBroadcastIntentRow{}, ErrInitialBroadcastConflict
		}
		if err := decoder.Decode(&struct{}{}); err != io.EOF {
			return sweepBroadcastIntentRow{}, ErrInitialBroadcastConflict
		}
	}
	row.WireBytes = bytes.Clone(row.WireBytes)
	row.Digest = bytes.Clone(row.Digest)
	return row, nil
}

func lockSweepBroadcastAttempts(
	tx *gorm.DB,
	intentID uuid.UUID,
) ([]sweepBroadcastAttemptRow, error) {
	var rows []sweepBroadcastAttemptRow
	result := tx.Raw(`
		SELECT id, signed_transaction_intent_id AS intent_id,
		       evm_sweep_leg_execution_id AS execution_id,
		       blockchain_id, attempt_number, attempt_token,
		       execution_fencing_token AS execution_fence,
		       reconciliation_case_id AS reconciliation_id,
		       reconciliation_fencing_token AS reconciliation_fence,
		       provider, worker_id, status,
		       safe_context = ?::jsonb AS prepared_context,
		       safe_context = ?::jsonb AS accepted_context,
		       safe_context = ?::jsonb AS rejected_context,
		       safe_context = ?::jsonb AS ambiguous_context,
		       provider_reference, safe_error_code,
		       started_at, completed_at, created_at, updated_at
		  FROM evm_sweep_broadcast_attempts
		 WHERE signed_transaction_intent_id = ?
		 ORDER BY attempt_number, id
		 FOR UPDATE
	`, sweepBroadcastPreparedContext, sweepBroadcastAcceptedContext,
		sweepBroadcastRejectedContext, sweepBroadcastAmbiguousContext,
		intentID).Scan(&rows)
	if result.Error != nil {
		return nil, fmt.Errorf("lock EVM sweep broadcast attempts: %w", result.Error)
	}
	if len(rows) == 0 {
		return nil, ErrInitialBroadcastConflict
	}
	return rows, nil
}

func lockSweepBroadcastAccount(
	tx *gorm.DB,
	reservation EVMSweepFeeReservation,
) (sweepBroadcastAccountRow, error) {
	var row sweepBroadcastAccountRow
	result := tx.Raw(`
		SELECT id, project_id, blockchain_id, chain_asset_id, status
		  FROM project_asset_accounts
		 WHERE id = ? AND project_id = ? AND blockchain_id = ?
		   AND chain_asset_id = ?
		 FOR UPDATE
	`, reservation.ProjectAssetAccountID, reservation.ProjectID,
		reservation.BlockchainID, reservation.NativeChainAssetID).Scan(&row)
	if result.Error != nil {
		return sweepBroadcastAccountRow{},
			fmt.Errorf("lock EVM sweep broadcast fee account: %w", result.Error)
	}
	if result.RowsAffected != 1 || row.ID != reservation.ProjectAssetAccountID ||
		row.Status != "active" {
		return sweepBroadcastAccountRow{}, ErrInitialBroadcastConflict
	}
	return row, nil
}

func reproveCurrentSweepBroadcast(
	tx *gorm.DB,
	state *sweepBroadcastState,
) error {
	if state == nil || state.Reference.CheckpointID == uuid.Nil ||
		state.ReferenceBlock.ID == uuid.Nil {
		return ErrInitialBroadcastConflict
	}
	databaseNow, err := loadPlanningDatabaseTime(tx)
	if err != nil {
		return err
	}
	if err := validatePreparationPlanFreshness(
		tx,
		state.Session,
		state.Item,
		state.Custody,
		state.Evidence,
		state.Reference,
		state.ReferenceBlock,
		databaseNow,
		state.Policy,
	); err != nil {
		return err
	}
	if err := verifySweepBroadcastEvidence(*state); err != nil {
		return err
	}
	return requireSweepBroadcastSolvency(tx, *state)
}

// verifySweepBroadcastEvidence reconstructs the exact transaction request from
// locked current custody plus the immutable plan, then delegates full wire
// decoding and signature verification to the shared outbound verifier.
func verifySweepBroadcastEvidence(state sweepBroadcastState) error {
	identity, err := state.Custody.sourceSignerIdentity(
		state.Session, state.Evidence.signerRole())
	if err != nil {
		return ErrInitialBroadcastConflict
	}
	switch state.Intent.Protocol {
	case TronProfile.Namespace:
		return verifyTronSweepBroadcastEvidence(state, identity)
	case SolanaProfile.Namespace:
		return verifySolanaSweepBroadcastEvidence(state, identity)
	case XRPLProfile.Namespace:
		return verifyXRPLSweepBroadcastEvidence(state, identity)
	}
	input, ok := executionTransferInput(
		state.Session, state.Item, state.Custody, state.Evidence,
	)
	if !ok {
		return ErrInitialBroadcastConflict
	}
	nonce, err := strconv.ParseUint(state.Allocation.Nonce, 10, 64)
	if err != nil {
		return ErrInitialBroadcastConflict
	}
	request, expectedIdentity, ok := persistedTransferRequest(
		identity, input, nonce,
	)
	if !ok || state.Intent.ProtocolIdentity != expectedIdentity ||
		state.Intent.Protocol != "evm" ||
		state.Intent.Serializer != evmSweepSerializer ||
		!canonicalSweepTransactionHash(state.Intent.TxHash) ||
		len(state.Intent.WireBytes) == 0 ||
		len(state.Intent.WireBytes) > 1<<20 ||
		len(state.Intent.Digest) != sha256.Size ||
		!validSignerKeyReference(state.Intent.KeyReference) ||
		!validSignerKeyVersion(state.Intent.KeyVersion) {
		return ErrInitialBroadcastConflict
	}
	var digest [sha256.Size]byte
	copy(digest[:], state.Intent.Digest)
	verified, err := evmoutbound.VerifyPersistedSignedTransaction(
		evmoutbound.PersistedSignedTransactionEvidence{
			WireBytes:        bytes.Clone(state.Intent.WireBytes),
			TxHash:           state.Intent.TxHash,
			SHA256:           digest,
			ProtocolIdentity: state.Intent.ProtocolIdentity,
		},
		identity.SourceAddress,
		request,
	)
	if err != nil || verified.TxHash() != state.Intent.TxHash ||
		verified.SHA256() != digest ||
		verified.ProtocolIdentity() != expectedIdentity {
		return ErrInitialBroadcastConflict
	}
	return nil
}

func (state sweepBroadcastState) matchesPrepared(
	prepared PreparedSweepAttempt,
) error {
	if !state.structuralIdentityValid() ||
		state.Execution.ExecutionID != prepared.ExecutionID ||
		state.Execution.FencingToken != prepared.ExecutionFencingToken ||
		state.NonceState.ID != prepared.NonceStateID ||
		state.Allocation.ID != prepared.NonceAllocationID ||
		state.Allocation.AllocationFence != prepared.AllocationFencingToken ||
		!sameSweepBroadcastNonce(state, prepared) ||
		state.Intent.ID != prepared.SignedIntentID ||
		state.Attempt.ID != prepared.BroadcastAttemptID ||
		state.Attempt.AttemptToken != prepared.BroadcastAttemptToken ||
		state.Attempt.AttemptNumber != prepared.AttemptNumber ||
		state.Attempt.Provider != prepared.ProviderID ||
		state.Intent.TxHash != prepared.TxHash ||
		!bytes.Equal(state.Intent.Digest, prepared.SignedTransactionSHA256[:]) ||
		!bytes.Equal(state.Intent.WireBytes, prepared.SignedTransactionBytes()) ||
		state.Intent.ProtocolIdentity != prepared.ProtocolIdentity ||
		state.Intent.KeyReference != prepared.SignerKeyReference ||
		state.Intent.KeyVersion != prepared.SignerKeyVersion ||
		!state.Intent.SignedAt.Equal(prepared.SignedAt) ||
		!state.Attempt.StartedAt.Equal(prepared.BroadcastStartedAt) {
		return ErrInitialBroadcastConflict
	}
	return verifySweepBroadcastEvidence(state)
}

func (state sweepBroadcastState) structuralIdentityValid() bool {
	if !state.Locator.valid() || state.Execution.ExecutionID == uuid.Nil ||
		state.Allocation.ID == uuid.Nil || state.Intent.ID == uuid.Nil ||
		state.Attempt.ID == uuid.Nil || state.Account.ID == uuid.Nil ||
		state.Execution.ExecutionID != state.Locator.ExecutionID ||
		state.Execution.ItemID != state.Item.ItemID ||
		state.Execution.SessionID != state.Session.SessionID ||
		state.Execution.ProjectID != state.Session.ProjectID ||
		state.Execution.BlockchainID != state.Session.BlockchainID ||
		state.Execution.ChainAssetID != state.Session.ChainAssetID ||
		state.Allocation.NonceStateID != state.NonceState.ID ||
		state.Allocation.BlockchainID != state.Session.BlockchainID ||
		state.Allocation.Address != state.Execution.SourceAddress ||
		state.Allocation.ExecutionID != state.Execution.ExecutionID ||
		state.Allocation.ExecutionFence != state.Execution.FencingToken ||
		state.Allocation.Generation != 1 ||
		state.Allocation.AllocationFence <= 0 ||
		state.Intent.ExecutionID != state.Execution.ExecutionID ||
		state.Intent.AllocationID != state.Allocation.ID ||
		state.Intent.ItemID != state.Item.ItemID ||
		state.Intent.BlockchainID != state.Session.BlockchainID ||
		state.Intent.Generation != 1 ||
		state.Intent.ExecutionFence != state.Execution.FencingToken ||
		state.Intent.SignedBy != state.Allocation.AllocatedBy ||
		state.Allocation.SignedAt == nil ||
		!state.Allocation.SignedAt.Equal(state.Intent.SignedAt) ||
		state.Attempt.IntentID != state.Intent.ID ||
		state.Attempt.ExecutionID != state.Execution.ExecutionID ||
		state.Attempt.BlockchainID != state.Session.BlockchainID ||
		state.Attempt.ExecutionFence != state.Execution.FencingToken ||
		state.Attempt.WorkerID != state.Intent.SignedBy ||
		state.Attempt.Provider == "" ||
		state.Intent.SignedAt.After(state.Attempt.StartedAt) ||
		state.Account.ID != state.Evidence.feeReservation.ProjectAssetAccountID {
		return false
	}
	return true
}

func (state sweepBroadcastState) structurallyReady() bool {
	return state.structuralIdentityValid() &&
		state.Attempt.AttemptNumber == 1 &&
		state.Attempt.ReconciliationID == nil &&
		state.Attempt.ReconciliationFence == nil &&
		state.Attempt.Status == "started" &&
		state.Attempt.PreparedContext &&
		state.Attempt.ProviderReference == nil &&
		state.Attempt.SafeErrorCode == nil &&
		state.Attempt.CompletedAt == nil &&
		state.Execution.Status == "signing" &&
		state.Execution.LeaseOwner != nil &&
		*state.Execution.LeaseOwner == state.Attempt.WorkerID &&
		state.Execution.FencingToken == state.Attempt.ExecutionFence &&
		state.Allocation.Status == "signed" &&
		state.Allocation.BroadcastAt == nil &&
		state.Allocation.TerminalAt == nil &&
		state.Reconciliation == nil
}

func (state sweepBroadcastState) initialReady() bool {
	return state.structurallyReady() && state.Execution.LeaseExpiresAt != nil
}

func (state sweepBroadcastState) expiredInitialReady(databaseNow time.Time) bool {
	return state.structurallyReady() &&
		state.Execution.LeaseExpiresAt != nil &&
		!state.Execution.LeaseExpiresAt.After(databaseNow)
}

func requireSweepBroadcastSolvency(
	tx *gorm.DB,
	state sweepBroadcastState,
) error {
	var solvent bool
	result := tx.Raw(`
		SELECT
		    COALESCE((
		        SELECT SUM(CASE WHEN posting.direction = 'credit'
		                        THEN posting.amount ELSE -posting.amount END)
		          FROM project_asset_postings AS posting
		         WHERE posting.project_asset_account_id = account.id
		    ), 0) >= COALESCE((
		        SELECT SUM(hold.amount)
		          FROM active_project_asset_holds AS hold
		         WHERE hold.project_asset_account_id = account.id
		    ), 0)
		    AND EXISTS (
		        SELECT 1
		          FROM active_project_asset_holds AS hold
		         WHERE hold.project_asset_account_id = account.id
		           AND hold.hold_kind = 'evm_sweep_fee'
		           AND hold.hold_id = ?
		           AND hold.owner_id = ?
		           AND hold.amount = ?
		    )
		    AND NOT EXISTS (
		        SELECT 1
		          FROM outbound_canonical_reorg_account_fences AS fence
		          JOIN outbound_canonical_reorg_cases AS reorg_case
		            ON reorg_case.id = fence.case_id
		         WHERE fence.project_asset_account_id = account.id
		           AND reorg_case.status <> 'resolved'
		    ) AS solvent
		  FROM project_asset_accounts AS account
		 WHERE account.id = ? AND account.status = 'active'
	`, state.Evidence.feeReservation.ID, state.Item.ItemID,
		state.Evidence.feeReservation.Amount, state.Account.ID).Scan(&solvent)
	if result.Error != nil {
		return fmt.Errorf("verify EVM sweep final-send solvency: %w", result.Error)
	}
	if result.RowsAffected != 1 || !solvent {
		return ErrInitialBroadcastConflict
	}
	return nil
}

func renewInitialBroadcastLease(
	tx *gorm.DB,
	state *sweepBroadcastState,
	leaseDuration time.Duration,
) error {
	if state == nil || state.Execution.LeaseOwner == nil {
		return ErrInitialBroadcastConflict
	}
	var renewed struct {
		ExpiresAt time.Time `gorm:"column:expires_at"`
	}
	result := tx.Raw(`
		WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
		UPDATE evm_sweep_leg_executions AS execution
		   SET lease_expires_at = GREATEST(
		           execution.lease_expires_at,
		           db_time.now + (? * INTERVAL '1 microsecond')
		       ),
		       updated_at = db_time.now
		  FROM db_time
		 WHERE execution.id = ?
		   AND execution.evm_sweep_item_id = ?
		   AND execution.blockchain_id = ?
		   AND execution.status = 'signing'
		   AND execution.lease_owner = ?
		   AND execution.lease_fencing_token = ?
		   AND execution.lease_expires_at > db_time.now
		 RETURNING execution.lease_expires_at AS expires_at
	`, leaseDuration.Microseconds(), state.Execution.ExecutionID,
		state.Item.ItemID, state.Session.BlockchainID,
		*state.Execution.LeaseOwner, state.Execution.FencingToken).Scan(&renewed)
	if result.Error != nil {
		return fmt.Errorf("renew EVM sweep final-send lease: %w", result.Error)
	}
	if result.RowsAffected != 1 || renewed.ExpiresAt.IsZero() {
		return ErrExecutionLeaseLost
	}
	expires := renewed.ExpiresAt.UTC()
	state.Execution.LeaseExpiresAt = &expires
	return nil
}

func persistInitialBroadcastAccepted(
	tx *gorm.DB,
	state sweepBroadcastState,
	providerHash string,
	now time.Time,
) error {
	if providerHash != state.Intent.TxHash {
		return ErrInitialBroadcastConflict
	}
	result := tx.Exec(`
		UPDATE evm_sweep_broadcast_attempts
		   SET status = 'accepted', provider_reference = ?,
		       safe_context = ?::jsonb, completed_at = ?, updated_at = ?
		 WHERE id = ? AND signed_transaction_intent_id = ?
		   AND evm_sweep_leg_execution_id = ? AND blockchain_id = ?
		   AND attempt_token = ? AND execution_fencing_token = ?
		   AND status = 'started' AND reconciliation_case_id IS NULL
		   AND reconciliation_fencing_token IS NULL
	`, providerHash, sweepBroadcastAcceptedContext, now, now,
		state.Attempt.ID, state.Intent.ID, state.Execution.ExecutionID,
		state.Session.BlockchainID, state.Attempt.AttemptToken,
		state.Execution.FencingToken)
	if err := requireInitialBroadcastRow(result); err != nil {
		return err
	}
	result = tx.Exec(`
		UPDATE evm_sweep_nonce_allocations
		   SET status = 'broadcast', broadcast_at = ?, updated_at = ?
		 WHERE id = ? AND nonce_state_id = ?
		   AND evm_sweep_leg_execution_id = ? AND blockchain_id = ?
		   AND allocation_fencing_token = ? AND status = 'signed'
	`, now, now, state.Allocation.ID, state.NonceState.ID,
		state.Execution.ExecutionID, state.Session.BlockchainID,
		state.Allocation.AllocationFence)
	if err := requireInitialBroadcastRow(result); err != nil {
		return err
	}
	return transitionInitialBroadcastExecution(
		tx, state, "broadcast", true, now,
	)
}

func persistInitialBroadcastReconciliation(
	tx *gorm.DB,
	state sweepBroadcastState,
	status string,
	safeCode string,
	sendAttempted bool,
	now time.Time,
) error {
	if status == "rejected" && sendAttempted ||
		status == "ambiguous" && !sendAttempted {
		return ErrInitialBroadcastConflict
	}
	return persistInitialBroadcastReconciliationWithActor(
		tx, state, status, safeCode, true, state.Attempt.WorkerID, now,
	)
}

func persistInitialBroadcastReconciliationWithActor(
	tx *gorm.DB,
	state sweepBroadcastState,
	status string,
	safeCode string,
	exactBytes bool,
	actor string,
	now time.Time,
) error {
	if (status != "rejected" && status != "ambiguous") ||
		!validSweepBroadcastCode(safeCode) ||
		!validSweepBroadcastActor(actor) {
		return ErrInitialBroadcastConflict
	}
	safeContext := sweepBroadcastRejectedContext
	if status == "ambiguous" {
		safeContext = sweepBroadcastAmbiguousContext
	}
	result := tx.Exec(`
		UPDATE evm_sweep_broadcast_attempts
		   SET status = ?, safe_error_code = ?, safe_context = ?::jsonb,
		       completed_at = ?, updated_at = ?
		 WHERE id = ? AND signed_transaction_intent_id = ?
		   AND evm_sweep_leg_execution_id = ? AND blockchain_id = ?
		   AND attempt_token = ? AND execution_fencing_token = ?
		   AND status = 'started' AND reconciliation_case_id IS NULL
		   AND reconciliation_fencing_token IS NULL
	`, status, safeCode, safeContext, now, now, state.Attempt.ID,
		state.Intent.ID, state.Execution.ExecutionID,
		state.Session.BlockchainID, state.Attempt.AttemptToken,
		state.Execution.FencingToken)
	if err := requireInitialBroadcastRow(result); err != nil {
		return err
	}
	result = tx.Exec(`
		UPDATE evm_sweep_nonce_allocations
		   SET status = 'reconciliation_required', updated_at = ?
		 WHERE id = ? AND nonce_state_id = ?
		   AND evm_sweep_leg_execution_id = ? AND blockchain_id = ?
		   AND allocation_fencing_token = ? AND status = 'signed'
	`, now, state.Allocation.ID, state.NonceState.ID,
		state.Execution.ExecutionID, state.Session.BlockchainID,
		state.Allocation.AllocationFence)
	if err := requireInitialBroadcastRow(result); err != nil {
		return err
	}
	if err := transitionInitialBroadcastExecution(
		tx, state, "reconciliation_required", false, now,
	); err != nil {
		return err
	}
	contextJSON, err := json.Marshal(struct {
		AttemptID  uuid.UUID `json:"broadcast_attempt_id"`
		IntentID   uuid.UUID `json:"signed_transaction_intent_id"`
		TxHash     string    `json:"tx_hash"`
		ExactBytes bool      `json:"exact_persisted_bytes"`
	}{
		AttemptID:  state.Attempt.ID,
		IntentID:   state.Intent.ID,
		TxHash:     state.Intent.TxHash,
		ExactBytes: exactBytes,
	})
	if err != nil {
		return ErrInitialBroadcastConflict
	}
	caseID := deterministicInitialBroadcastCaseID(state.Intent.ID)
	reason := "ambiguous_broadcast"
	if status == "rejected" {
		reason = "known_no_send"
	}
	result = tx.Exec(`
		INSERT INTO evm_sweep_reconciliation_cases (
			id, project_id, blockchain_id, evm_sweep_leg_execution_id,
			signed_transaction_intent_id, broadcast_attempt_id,
			generation, reason_code, status, attempt_count, max_attempts,
			next_attempt_at, lease_fencing_token,
			safe_context, created_by, created_at, updated_at
		) VALUES (
			?, ?, ?, ?, ?, ?, 1, ?, 'pending', 0, 20,
			?, 0, ?::jsonb, ?, ?, ?
		)
	`, caseID, state.Session.ProjectID, state.Session.BlockchainID,
		state.Execution.ExecutionID, state.Intent.ID, state.Attempt.ID,
		reason, now, string(contextJSON), actor, now, now)
	return requireInitialBroadcastRow(result)
}

func transitionInitialBroadcastExecution(
	tx *gorm.DB,
	state sweepBroadcastState,
	status string,
	requireLive bool,
	now time.Time,
) error {
	livePredicate := ""
	if requireLive {
		livePredicate = " AND execution.lease_expires_at > clock_timestamp()"
	}
	result := tx.Exec(`
		UPDATE evm_sweep_leg_executions AS execution
		   SET status = ?, lease_owner = NULL, lease_acquired_at = NULL,
		       lease_expires_at = NULL, updated_at = ?
		 WHERE execution.id = ? AND execution.evm_sweep_item_id = ?
		   AND execution.session_id = ? AND execution.project_id = ?
		   AND execution.blockchain_id = ?
		   AND execution.status = 'signing'
		   AND execution.lease_owner = ?
		   AND execution.lease_fencing_token = ?
	`+livePredicate, status, now, state.Execution.ExecutionID,
		state.Item.ItemID, state.Session.SessionID, state.Session.ProjectID,
		state.Session.BlockchainID, state.Attempt.WorkerID,
		state.Execution.FencingToken)
	return requireInitialBroadcastRow(result)
}

func verifySweepBroadcastTerminalReplay(
	state sweepBroadcastState,
) error {
	if !state.structuralIdentityValid() ||
		state.Attempt.CompletedAt == nil ||
		state.Attempt.Status == "started" {
		return ErrInitialBroadcastConflict
	}
	switch state.Attempt.Status {
	case "accepted":
		if !state.Attempt.AcceptedContext ||
			state.Attempt.ProviderReference == nil ||
			*state.Attempt.ProviderReference != state.Intent.TxHash ||
			state.Attempt.SafeErrorCode != nil ||
			state.Execution.Status != "broadcast" ||
			state.Execution.LeaseOwner != nil ||
			state.Execution.LeaseAcquiredAt != nil ||
			state.Execution.LeaseExpiresAt != nil ||
			state.Allocation.Status != "broadcast" ||
			state.Allocation.BroadcastAt == nil ||
			!state.Allocation.BroadcastAt.Equal(*state.Attempt.CompletedAt) ||
			state.Reconciliation != nil {
			return ErrInitialBroadcastConflict
		}
	case "rejected", "ambiguous":
		expectedContext := state.Attempt.RejectedContext
		if state.Attempt.Status == "ambiguous" {
			expectedContext = state.Attempt.AmbiguousContext
		}
		if !expectedContext || state.Attempt.ProviderReference != nil ||
			state.Attempt.SafeErrorCode == nil ||
			!validSweepBroadcastCode(*state.Attempt.SafeErrorCode) ||
			state.Execution.Status != "reconciliation_required" ||
			state.Execution.LeaseOwner != nil ||
			state.Execution.LeaseAcquiredAt != nil ||
			state.Execution.LeaseExpiresAt != nil ||
			state.Allocation.Status != "reconciliation_required" ||
			state.Allocation.BroadcastAt != nil ||
			state.Reconciliation == nil ||
			state.Reconciliation.ID !=
				deterministicInitialBroadcastCaseID(state.Intent.ID) ||
			state.Reconciliation.ProjectID != state.Session.ProjectID ||
			state.Reconciliation.BlockchainID != state.Session.BlockchainID ||
			state.Reconciliation.ExecutionID != state.Execution.ExecutionID ||
			state.Reconciliation.IntentID != state.Intent.ID ||
			state.Reconciliation.AttemptID != state.Attempt.ID {
			return ErrInitialBroadcastConflict
		}
	default:
		return ErrInitialBroadcastConflict
	}
	return verifySweepBroadcastEvidence(state)
}

func findExpiredInitialBroadcast(
	db *gorm.DB,
	networkIDs []uuid.UUID,
) (sweepBroadcastLocator, bool, error) {
	var locator sweepBroadcastLocator
	result := db.Raw(`
		WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
		SELECT execution.id AS execution_id,
		       execution.evm_sweep_item_id AS item_id,
		       execution.session_id, execution.project_id,
		       execution.blockchain_id, execution.chain_asset_id,
		       allocation.nonce_state_id,
		       allocation.id AS allocation_id,
		       intent.id AS intent_id,
		       attempt.id AS attempt_id,
		       attempt.attempt_token,
		       attempt.status AS attempt_status
		  FROM evm_sweep_broadcast_attempts AS attempt
		  JOIN evm_sweep_signed_transaction_intents AS intent
		    ON intent.id = attempt.signed_transaction_intent_id
		   AND intent.evm_sweep_leg_execution_id =
		       attempt.evm_sweep_leg_execution_id
		   AND intent.blockchain_id = attempt.blockchain_id
		  JOIN evm_sweep_nonce_allocations AS allocation
		    ON allocation.id = intent.evm_sweep_nonce_allocation_id
		   AND allocation.evm_sweep_leg_execution_id =
		       intent.evm_sweep_leg_execution_id
		   AND allocation.blockchain_id = intent.blockchain_id
		  JOIN evm_sweep_leg_executions AS execution
		    ON execution.id = intent.evm_sweep_leg_execution_id
		   AND execution.blockchain_id = intent.blockchain_id
		 CROSS JOIN db_time
		 WHERE attempt.status = 'started'
		   AND attempt.reconciliation_case_id IS NULL
		   AND attempt.reconciliation_fencing_token IS NULL
		   AND attempt.provider_reference IS NULL
		   AND attempt.safe_error_code IS NULL
		   AND attempt.completed_at IS NULL
		   AND execution.status = 'signing'
		   AND execution.lease_expires_at IS NOT NULL
		   AND execution.lease_expires_at <= db_time.now
		   AND execution.blockchain_id IN ?
		 ORDER BY execution.lease_expires_at, attempt.started_at, attempt.id
		 LIMIT 1
	`, networkIDs).Scan(&locator)
	if result.Error != nil {
		return sweepBroadcastLocator{}, false,
			fmt.Errorf("find expired initial EVM sweep broadcast: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return sweepBroadcastLocator{}, false, nil
	}
	if !locator.valid() {
		return sweepBroadcastLocator{}, false, ErrInitialBroadcastConflict
	}
	return locator, true, nil
}

func validInitialBroadcastAttempt(prepared PreparedSweepAttempt) bool {
	return prepared.ExecutionID != uuid.Nil &&
		prepared.ExecutionFencingToken > 0 &&
		prepared.NonceStateID != uuid.Nil &&
		prepared.NonceAllocationID != uuid.Nil &&
		prepared.AllocationFencingToken > 0 &&
		prepared.SignedIntentID != uuid.Nil &&
		prepared.BroadcastAttemptID != uuid.Nil &&
		prepared.BroadcastAttemptToken != uuid.Nil &&
		prepared.AttemptNumber == 1 &&
		validObservationProvider(prepared.ProviderID) &&
		canonicalSweepTransactionHash(prepared.TxHash) &&
		len(prepared.SignedTransactionBytes()) > 0 &&
		len(prepared.SignedTransactionBytes()) <= 1<<20 &&
		!prepared.SignedAt.IsZero() &&
		!prepared.BroadcastStartedAt.IsZero() &&
		!prepared.BroadcastStartedAt.Before(prepared.SignedAt)
}

func validInitialBroadcastBudget(
	leaseDuration time.Duration,
	callbackTimeout time.Duration,
) bool {
	return leaseDuration.Microseconds() > 0 &&
		leaseDuration <= maxExecutionLeaseDuration &&
		callbackTimeout.Microseconds() > 0 &&
		callbackTimeout < leaseDuration-sweepBroadcastPersistenceTimeout
}

func validSweepBroadcastActor(value string) bool {
	return value != "" && value == strings.TrimSpace(value) && len(value) <= 255
}

func validSweepBroadcastCode(value string) bool {
	if value == "" || len(value) > 100 ||
		value[0] < 'a' || value[0] > 'z' {
		return false
	}
	for _, character := range value {
		if character >= 'a' && character <= 'z' ||
			character >= '0' && character <= '9' ||
			character == '_' {
			continue
		}
		return false
	}
	return true
}

func deterministicInitialBroadcastCaseID(intentID uuid.UUID) uuid.UUID {
	return uuid.NewSHA1(intentID, []byte("reconciliation:1"))
}

func sweepBroadcastDatabaseTime(tx *gorm.DB) (time.Time, error) {
	var now time.Time
	if err := tx.Raw("SELECT clock_timestamp()").Scan(&now).Error; err != nil {
		return time.Time{},
			fmt.Errorf("read initial EVM sweep broadcast time: %w", err)
	}
	return now.UTC(), nil
}

func requireInitialBroadcastRow(result *gorm.DB) error {
	if result.Error != nil {
		return fmt.Errorf("persist initial EVM sweep broadcast: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrInitialBroadcastConflict
	}
	return nil
}

func initialBroadcastOutcomeError(outcome string) error {
	switch outcome {
	case "accepted":
		return nil
	case "rejected":
		return ErrInitialBroadcastRejected
	case "ambiguous":
		return ErrInitialBroadcastAmbiguous
	default:
		return ErrInitialBroadcastConflict
	}
}

func normalizeInitialBroadcastError(err error) error {
	if err == nil {
		return nil
	}
	for _, sentinel := range []error{
		ErrInvalidInitialBroadcast,
		ErrInitialBroadcastConflict,
		ErrInitialBroadcastRejected,
		ErrInitialBroadcastAmbiguous,
		ErrInitialBroadcastUnavailable,
		context.Canceled,
		context.DeadlineExceeded,
	} {
		if errors.Is(err, sentinel) {
			return sentinel
		}
	}
	if errors.Is(err, ErrExecutionUnavailable) ||
		errors.Is(err, ErrPolicyUnavailable) ||
		errors.Is(err, ErrCheckpointUnavailable) {
		return ErrInitialBroadcastUnavailable
	}
	if mapped := normalizeExecutionPostgresError(err); mapped != nil {
		if errors.Is(mapped, ErrExecutionUnavailable) {
			return ErrInitialBroadcastUnavailable
		}
	}
	return ErrInitialBroadcastConflict
}

func normalizeInitialBroadcastRecoveryError(err error) error {
	if errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if errors.Is(err, ErrExecutionUnavailable) ||
		errors.Is(err, ErrPolicyUnavailable) ||
		errors.Is(err, ErrCheckpointUnavailable) {
		return ErrInitialBroadcastUnavailable
	}
	if mapped := normalizeExecutionPostgresError(err); mapped != nil &&
		errors.Is(mapped, ErrExecutionUnavailable) {
		return ErrInitialBroadcastUnavailable
	}
	return ErrInitialBroadcastRecovery
}

// verifyTronSweepBroadcastEvidence is the Tron arm of evidence verification.
//
// It reuses the shared verifier in tronoutbound rather than restating its checks,
// and supplies the reference block number from the sidecar because the signed body
// does not carry it. What it adds on top is the sweep-lane framing the EVM arm also
// asserts: the serializer must be this lane's, the key evidence must be
// well-formed, and the allocation must carry no nonce.
func verifyTronSweepBroadcastEvidence(
	state sweepBroadcastState,
	identity SourceSignerIdentity,
) error {
	if state.Intent.Serializer != tronSweepSerializer ||
		state.Intent.TronRefBlockNumber == nil ||
		len(state.Intent.NonEVMIdentity) == 0 ||
		len(state.Intent.WireBytes) == 0 ||
		len(state.Intent.WireBytes) > 1<<20 ||
		len(state.Intent.Digest) != sha256.Size ||
		!validSignerKeyReference(state.Intent.KeyReference) ||
		!validSignerKeyVersion(state.Intent.KeyVersion) {
		return ErrInitialBroadcastConflict
	}
	// A Tron allocation burns no replay slot. A nonce here would mean the lane
	// committed one that these bytes cannot honour.
	if state.Allocation.Nonce != "" {
		return ErrInitialBroadcastConflict
	}
	var digest [sha256.Size]byte
	copy(digest[:], state.Intent.Digest)
	verified, err := tronoutbound.VerifyPersistedSignedTransaction(
		tronoutbound.PersistedSignedTransactionEvidence{
			WireBytes:        bytes.Clone(state.Intent.WireBytes),
			TxHash:           state.Intent.TxHash,
			SHA256:           digest,
			ProtocolIdentity: state.Intent.NonEVMIdentity,
		},
		identity.SourceAddress,
		*state.Intent.TronRefBlockNumber,
	)
	if err != nil || verified.TxHash() != state.Intent.TxHash ||
		verified.SHA256() != digest {
		return ErrInitialBroadcastConflict
	}
	// The bytes must spend to where the plan said. The verifier proved they spend
	// FROM the expected source; this is the other half.
	if verified.Parameters().DestinationAddress !=
		state.Evidence.destinationAddress() {
		return ErrInitialBroadcastConflict
	}
	return nil
}

// sameSweepBroadcastNonce compares the persisted allocation nonce against the
// prepared one, per family.
//
// On EVM the allocation carries a decimal nonce and the prepared attempt carries
// the same number. On Tron the allocation carries SQL NULL -- read as an empty
// string -- and the prepared attempt carries zero, so a direct
// `Nonce != FormatUint(prepared.Nonce)` comparison read "" against "0" and
// rejected every Tron broadcast.
func sameSweepBroadcastNonce(
	state sweepBroadcastState,
	prepared PreparedSweepAttempt,
) bool {
	// The EVM family is the exception, not the rule, and this is written that way
	// round on purpose. Listing the nonce-LESS families instead means every later
	// chain has to be remembered here, and forgetting one reads "" against "0"
	// and rejects every broadcast on it — silently, as an ordinary conflict.
	if state.Intent.Protocol != "evm" {
		return state.Allocation.Nonce == "" && prepared.Nonce == 0
	}
	return state.Allocation.Nonce == strconv.FormatUint(prepared.Nonce, 10)
}

// verifySolanaSweepBroadcastEvidence re-derives a consolidation from its stored
// bytes and refuses any disagreement with the rows that stored it.
//
// It is the same shape as the Tron verifier and checks one more thing: a Solana
// transaction's FEE PAYER is a separate account from its authority, so the
// treasury's participation has to be proved as well as the deposit wallet's. The
// destination check is the fee payer check here — on a consolidation the
// treasury is both.
func verifySolanaSweepBroadcastEvidence(
	state sweepBroadcastState,
	identity SourceSignerIdentity,
) error {
	if state.Intent.Serializer != solanaSweepSerializer ||
		state.Intent.SolanaHorizon == nil || *state.Intent.SolanaHorizon <= 0 ||
		state.Intent.SolanaBlockhash == nil ||
		state.Intent.SolanaFeePayer == nil ||
		len(state.Intent.NonEVMIdentity) == 0 ||
		len(state.Intent.WireBytes) == 0 ||
		len(state.Intent.WireBytes) > 1<<20 ||
		len(state.Intent.Digest) != sha256.Size ||
		!validSignerKeyReference(state.Intent.KeyReference) ||
		!validSignerKeyVersion(state.Intent.KeyVersion) {
		return ErrInitialBroadcastConflict
	}
	// A Solana allocation burns no replay slot. A nonce here would mean the lane
	// committed one that these bytes cannot honour.
	if state.Allocation.Nonce != "" {
		return ErrInitialBroadcastConflict
	}
	// The fee payer must be where this leg's money is going. On a consolidation
	// those are one account by definition, and a sidecar naming a different one
	// would settle against a sender that is not the treasury.
	if *state.Intent.SolanaFeePayer != state.Evidence.destinationAddress() {
		return ErrInitialBroadcastConflict
	}
	var digest [sha256.Size]byte
	copy(digest[:], state.Intent.Digest)
	if err := verifyPersistedSolanaSweep(
		bytes.Clone(state.Intent.WireBytes),
		state.Intent.TxHash,
		digest,
		state.Intent.NonEVMIdentity,
		identity.SourceAddress,
		*state.Intent.SolanaFeePayer,
		*state.Intent.SolanaBlockhash,
		uint64(*state.Intent.SolanaHorizon),
	); err != nil {
		return ErrInitialBroadcastConflict
	}
	return nil
}

// verifyXRPLSweepBroadcastEvidence re-derives a consolidation's identity from
// its stored bytes and refuses any disagreement with the rows that stored it.
//
// It is the same shape as the Tron and Solana verifiers with one difference in
// what it CAN prove. Those two parse the serialization and read the destination
// out of it; this one hashes the bytes under XRPL's own transaction-id prefix
// and proves the id column covers them. See verifyPersistedXRPLSweep for why —
// this deployment has no XRPL binary decoder, and the honest consequence is
// recorded there rather than papered over here.
//
// The destination is therefore checked against the LEG rather than against the
// bytes: the execution row's destination must be the plan's treasury, which is
// what lockPreparationAuthority already pinned before the signature existed.
func verifyXRPLSweepBroadcastEvidence(
	state sweepBroadcastState,
	identity SourceSignerIdentity,
) error {
	if state.Intent.Serializer != xrplSweepSerializer ||
		state.Intent.XRPLSequence == nil || *state.Intent.XRPLSequence <= 0 ||
		state.Intent.XRPLLastLedger == nil || *state.Intent.XRPLLastLedger <= 0 ||
		state.Intent.XRPLSource == nil ||
		len(state.Intent.NonEVMIdentity) == 0 ||
		len(state.Intent.WireBytes) == 0 ||
		len(state.Intent.WireBytes) > 1<<20 ||
		len(state.Intent.Digest) != sha256.Size ||
		!validSignerKeyReference(state.Intent.KeyReference) ||
		!validSignerKeyVersion(state.Intent.KeyVersion) {
		return ErrInitialBroadcastConflict
	}
	// An XRPL allocation burns no replay slot: the sequence lives in the sidecar.
	// A nonce here would mean the lane committed one that these bytes cannot
	// honour.
	if state.Allocation.Nonce != "" {
		return ErrInitialBroadcastConflict
	}
	// On XRPL the account that signs is the account that pays and the account the
	// money leaves, so one identity covers all three — unlike Solana, where the
	// fee payer is a separate account and has to be proved separately.
	if *state.Intent.XRPLSource != identity.SourceAddress ||
		state.Evidence.destinationAddress() == identity.SourceAddress {
		return ErrInitialBroadcastConflict
	}
	var digest [sha256.Size]byte
	copy(digest[:], state.Intent.Digest)
	return verifyPersistedXRPLSweep(
		bytes.Clone(state.Intent.WireBytes),
		state.Intent.TxHash,
		digest,
		state.Intent.NonEVMIdentity,
		identity.SourceAddress,
		*state.Intent.XRPLSource,
		uint32(*state.Intent.XRPLSequence),
		uint32(*state.Intent.XRPLLastLedger),
	)
}
