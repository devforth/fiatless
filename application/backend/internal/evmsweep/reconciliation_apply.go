package evmsweep

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Never rebuilds, re-signs or sends; only an exact pending nonce opens a started rebroadcast attempt.
func (s *ExecutionStore) ApplySweepReconciliationObservation(
	ctx context.Context,
	lease SweepReconciliationLease,
	observation SweepReconciliationObservation,
	retryDelay time.Duration,
) (SweepReconciliationOutcome, *SweepRebroadcastAuthorization, error) {
	if s == nil || s.db == nil || ctx == nil ||
		!validSweepReconciliationLease(lease) ||
		!validSweepReconciliationObservation(observation) ||
		!validSweepReconciliationRetryDelay(retryDelay) {
		return SweepReconciliationOutcome{}, nil, ErrInvalidSweepReconciliation
	}

	var (
		outcome       SweepReconciliationOutcome
		authorization *SweepRebroadcastAuthorization
		escalated     bool
	)
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		locator, err := locateSweepBroadcast(
			tx,
			sweepReconciliationLocatorFromLease(lease),
		)
		if err != nil {
			return err
		}
		state, err := lockSweepBroadcastState(tx, s, locator, persistedEvidence)
		if err != nil {
			return err
		}
		if !sweepReconciliationStateMatchesLease(state, lease) ||
			verifySweepBroadcastEvidence(state) != nil {
			return ErrSweepReconciliationConflict
		}
		reconciliation := *state.Reconciliation
		if !liveSweepReconciliationLease(reconciliation, lease) {
			return ErrSweepReconciliationLeaseLost
		}

		decision, code := classifySweepReconciliationObservation(
			state.Intent.TxHash,
			state.Intent.WireBytes,
			lease.Nonce,
			observation,
		)
		if decision == sweepReconciliationDecisionInvalid {
			decision, code = sweepReconciliationDecisionAttention,
				sweepReconciliationEvidenceInvalidCode
		}

		// Replay returns the existing attempt instead of opening a second one for the same signed transaction.
		if existing := currentFenceSweepAttempt(
			state.Attempts, reconciliation,
		); existing != nil {
			if decision != sweepReconciliationDecisionRebroadcast ||
				existing.Status != "started" {
				return ErrSweepReconciliationConflict
			}
			authorized, err := sweepRebroadcastAuthorizationFrom(
				state, reconciliation, lease, *existing,
			)
			if err != nil {
				return err
			}
			authorization = &authorized
			outcome = startedSweepRebroadcastOutcome(state, authorized)
			return nil
		}

		switch decision {
		case sweepReconciliationDecisionResolve:
			if err := resolveSweepReconciliationCase(
				tx, state, reconciliation, sweepReconciliationObservedResolution,
			); err != nil {
				return err
			}
			outcome = SweepReconciliationOutcome{
				Kind:   SweepReconciliationResolvedNoSend,
				CaseID: reconciliation.ID,
				TxHash: state.Intent.TxHash,
				Code:   code,
			}
			return nil
		case sweepReconciliationDecisionAttention:
			if err := requestSweepReconciliationAttention(
				tx, reconciliation, code, code,
			); err != nil {
				return err
			}
			outcome = SweepReconciliationOutcome{
				Kind:   SweepReconciliationAttentionNoSend,
				CaseID: reconciliation.ID,
				TxHash: state.Intent.TxHash,
				Code:   code,
			}
			escalated = true
			return nil
		case sweepReconciliationDecisionRetry:
			outcome, escalated, err = finishRunningSweepReconciliation(
				tx, reconciliation, retryDelay, code,
			)
			if err != nil {
				return err
			}
			outcome.TxHash = state.Intent.TxHash
			return nil
		case sweepReconciliationDecisionRebroadcast:
			authorized, err := openSweepRebroadcastAttempt(
				tx, state, reconciliation, lease, observation.ProviderID,
			)
			if err != nil {
				return err
			}
			authorization = &authorized
			outcome = startedSweepRebroadcastOutcome(state, authorized)
			return nil
		default:
			return ErrSweepReconciliationConflict
		}
	})
	if err != nil {
		return SweepReconciliationOutcome{}, nil,
			normalizeSweepReconciliationError(err)
	}
	if escalated {
		return outcome, nil, ErrSweepReconciliationEscalated
	}
	return outcome, authorization, nil
}

// Same bytes, never re-signed; a nonce-gate failure is a proven no-send, a send failure ambiguous.
func (s *ExecutionStore) RebroadcastSweepReconciliation(
	ctx context.Context,
	authorization SweepRebroadcastAuthorization,
	leaseDuration time.Duration,
	callbackTimeout time.Duration,
	retryDelay time.Duration,
	pendingNonce SweepPendingNonceCallback,
	rawSend SweepRawSendCallback,
) (SweepReconciliationOutcome, error) {
	if s == nil || s.db == nil || ctx == nil ||
		pendingNonce == nil || rawSend == nil ||
		!validSweepRebroadcastAuthorization(authorization) ||
		!validSweepReconciliationRetryDelay(retryDelay) ||
		!validInitialBroadcastBudget(leaseDuration, callbackTimeout) {
		return SweepReconciliationOutcome{}, ErrInvalidSweepReconciliation
	}

	sendEntered := false
	var outcome SweepReconciliationOutcome
	escalated := false
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		expected, err := sweepRebroadcastLocator(tx, authorization)
		if err != nil {
			return err
		}
		locator, err := locateSweepBroadcast(tx, expected)
		if err != nil {
			return err
		}
		// Bytes that never left the process go out, as an initial send would, only below the scanner's reference.
		authority := persistedEvidence
		if locator.AttemptStatus == "rejected" {
			authority = currentReference
		}
		state, err := lockSweepBroadcastState(tx, s, locator, authority)
		if err != nil {
			return err
		}
		if !validSweepReconciliationRootState(state) ||
			verifySweepBroadcastEvidence(state) != nil ||
			!sweepRebroadcastMatchesState(state, authorization) {
			return ErrSweepReconciliationConflict
		}
		reconciliation := *state.Reconciliation
		if reconciliation.Status != "running" ||
			reconciliation.LeaseOwner == nil ||
			*reconciliation.LeaseOwner != authorization.Owner ||
			reconciliation.LeaseFence != authorization.ReconciliationFence {
			return ErrSweepReconciliationLeaseLost
		}
		attempt := currentFenceSweepAttempt(state.Attempts, reconciliation)
		if attempt == nil ||
			attempt.ID != authorization.BroadcastAttemptID ||
			attempt.AttemptToken != authorization.BroadcastAttemptToken ||
			attempt.AttemptNumber != authorization.AttemptNumber ||
			attempt.Provider != authorization.ProviderID {
			return ErrSweepReconciliationConflict
		}

		// Terminal evidence is replayed, never re-sent.
		switch attempt.Status {
		case "accepted":
			outcome = sweepRebroadcastOutcome(
				SweepReconciliationRebroadcastAccepted, state, *attempt, "",
			)
			return nil
		case "ambiguous":
			outcome = sweepRebroadcastOutcome(
				SweepReconciliationRebroadcastAmbiguous, state, *attempt,
				safeSweepAttemptCode(*attempt),
			)
			return nil
		case "rejected":
			outcome = sweepRebroadcastOutcome(
				SweepReconciliationRetryNoSend, state, *attempt,
				safeSweepAttemptCode(*attempt),
			)
			return nil
		case "started":
		default:
			return ErrSweepReconciliationConflict
		}
		if authority == currentReference {
			if err := requireNoEvidenceAboveReference(tx, state.Item.ItemID, state.ReferenceBlock); err != nil {
				return err
			}
		}

		// Renew the case lease before the first external call: acceptance must prove a live fenced callback.
		if err := renewLockedSweepReconciliationLease(
			tx, reconciliation, leaseDuration,
		); err != nil {
			return err
		}

		nonceContext, cancelNonce := context.WithTimeout(ctx, callbackTimeout)
		observedNonce, nonceErr := pendingNonce(
			nonceContext,
			authorization.BlockchainID,
			authorization.SourceAddress,
		)
		cancelNonce()
		if nonceErr != nil || observedNonce != authorization.Nonce {
			code := sweepReconciliationPreSendFailedCode
			if nonceErr == nil {
				code = sweepReconciliationNonceAheadCode
				if observedNonce < authorization.Nonce {
					code = sweepReconciliationNonceBehindCode
				}
			}
			// Nothing reached the network: a proven no-send rejection, not an ambiguous outcome.
			if err := terminalizeSweepRebroadcastAttempt(
				tx, *attempt, "rejected", code,
			); err != nil {
				return err
			}
			outcome, escalated, err = finishRunningSweepReconciliation(
				tx, reconciliation, retryDelay, code,
			)
			if err != nil {
				return err
			}
			outcome.BroadcastAttemptID = attempt.ID
			outcome.AttemptNumber = attempt.AttemptNumber
			outcome.TxHash = state.Intent.TxHash
			return nil
		}

		sendContext, cancelSend := context.WithTimeout(ctx, callbackTimeout)
		sendEntered = true
		providerHash, sendErr := rawSend(sendContext, SweepRebroadcastRequest{
			BlockchainID:           authorization.BlockchainID,
			SourceAddress:          authorization.SourceAddress,
			Nonce:                  authorization.Nonce,
			TxHash:                 state.Intent.TxHash,
			signedTransactionBytes: bytes.Clone(state.Intent.WireBytes),
		})
		cancelSend()

		now, err := sweepBroadcastDatabaseTime(tx)
		if err != nil {
			return err
		}
		if sendErr != nil || providerHash != state.Intent.TxHash {
			code := sweepReconciliationSendAmbiguousCode
			if sendErr == nil {
				code = sweepReconciliationCallbackInvalidCode
			}
			if err := terminalizeSweepRebroadcastAttempt(
				tx, *attempt, "ambiguous", code,
			); err != nil {
				return err
			}
			outcome, escalated, err = finishRunningSweepReconciliation(
				tx, reconciliation, retryDelay, code,
			)
			if err != nil {
				return err
			}
			outcome.Kind = SweepReconciliationRebroadcastAmbiguous
			outcome.BroadcastAttemptID = attempt.ID
			outcome.AttemptNumber = attempt.AttemptNumber
			outcome.TxHash = state.Intent.TxHash
			return nil
		}

		if err := acceptSweepRebroadcast(
			tx, state, reconciliation, *attempt, providerHash, now,
		); err != nil {
			return err
		}
		outcome = sweepRebroadcastOutcome(
			SweepReconciliationRebroadcastAccepted, state, *attempt, "",
		)
		return nil
	})
	if err == nil {
		if escalated {
			return outcome, ErrSweepReconciliationEscalated
		}
		return outcome, nil
	}

	// The bytes may be on the network: record the ambiguity on a fresh context a failed commit cannot erase.
	status, code := "ambiguous", sweepReconciliationSendAmbiguousCode
	if !sendEntered {
		// Back-pressure before the send: nothing left, so the case retries without spending its attempt.
		status, code = "rejected", sweepReconciliationPreSendFailedCode
	}
	if sendEntered || errors.Is(err, ErrCheckpointUnavailable) {
		cleanupContext, cancel := context.WithTimeout(
			context.WithoutCancel(ctx),
			sweepBroadcastPersistenceTimeout,
		)
		defer cancel()
		cleanupOutcome, cleanupErr := s.cleanupSweepRebroadcast(
			cleanupContext, authorization, retryDelay, status, code,
		)
		if cleanupErr == nil {
			return cleanupOutcome, nil
		}
	}
	return SweepReconciliationOutcome{}, normalizeSweepReconciliationError(err)
}

func (s *ExecutionStore) cleanupSweepRebroadcast(
	ctx context.Context,
	authorization SweepRebroadcastAuthorization,
	retryDelay time.Duration,
	status, code string,
) (SweepReconciliationOutcome, error) {
	kind := SweepReconciliationRebroadcastAmbiguous
	if status == "rejected" {
		kind = SweepReconciliationRetryNoSend
	}
	var outcome SweepReconciliationOutcome
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		expected, err := sweepRebroadcastLocator(tx, authorization)
		if err != nil {
			return err
		}
		locator, err := locateSweepBroadcast(tx, expected)
		if err != nil {
			return err
		}
		state, err := lockSweepBroadcastState(tx, s, locator, persistedEvidence)
		if err != nil {
			return err
		}
		if !validSweepReconciliationRootState(state) ||
			!sweepRebroadcastMatchesState(state, authorization) {
			return ErrSweepReconciliationConflict
		}
		reconciliation := *state.Reconciliation
		attempt := currentFenceSweepAttempt(state.Attempts, reconciliation)
		if attempt == nil || attempt.ID != authorization.BroadcastAttemptID ||
			attempt.AttemptToken != authorization.BroadcastAttemptToken {
			return ErrSweepReconciliationConflict
		}
		if attempt.Status != "started" {
			outcome = sweepRebroadcastOutcome(kind, state, *attempt, safeSweepAttemptCode(*attempt))
			return nil
		}
		if reconciliation.Status != "running" ||
			reconciliation.LeaseOwner == nil ||
			*reconciliation.LeaseOwner != authorization.Owner ||
			reconciliation.LeaseFence != authorization.ReconciliationFence {
			return ErrSweepReconciliationLeaseLost
		}
		if err := terminalizeSweepRebroadcastAttempt(tx, *attempt, status, code); err != nil {
			return err
		}
		if _, _, err := finishRunningSweepReconciliation(tx, reconciliation, retryDelay, code); err != nil {
			return err
		}
		outcome = sweepRebroadcastOutcome(kind, state, *attempt, code)
		return nil
	})
	if err != nil {
		return SweepReconciliationOutcome{},
			normalizeSweepReconciliationError(err)
	}
	return outcome, nil
}

// Persisted before any send authorization leaves the database.
func openSweepRebroadcastAttempt(
	tx *gorm.DB,
	state sweepBroadcastState,
	reconciliation sweepBroadcastReconciliationRow,
	lease SweepReconciliationLease,
	providerID string,
) (SweepRebroadcastAuthorization, error) {
	if !validObservationProvider(providerID) ||
		reconciliation.LeaseOwner == nil {
		return SweepRebroadcastAuthorization{}, ErrSweepReconciliationConflict
	}
	// The fence, not the count: a refunded claim keeps its fence.
	attemptNumber := int(reconciliation.LeaseFence) + 1
	if attemptNumber <= 1 {
		return SweepRebroadcastAuthorization{}, ErrSweepReconciliationConflict
	}
	attemptID := deterministicSweepRebroadcastID(
		reconciliation.ID, reconciliation.LeaseFence, "attempt",
	)
	attemptToken := deterministicSweepRebroadcastID(
		reconciliation.ID, reconciliation.LeaseFence, "token",
	)
	result := tx.Exec(`
		WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
		INSERT INTO evm_sweep_broadcast_attempts (
			id, signed_transaction_intent_id, evm_sweep_leg_execution_id,
			blockchain_id, attempt_number, attempt_token,
			execution_fencing_token, reconciliation_case_id,
			reconciliation_fencing_token, provider, worker_id, status,
			safe_context, started_at, created_at, updated_at
		)
		SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'started', ?::jsonb,
		       db_time.now, db_time.now, db_time.now
		  FROM db_time
	`, attemptID, state.Intent.ID, state.Execution.ExecutionID,
		state.Session.BlockchainID, attemptNumber, attemptToken,
		state.Intent.ExecutionFence, reconciliation.ID,
		reconciliation.LeaseFence, providerID, *reconciliation.LeaseOwner,
		sweepBroadcastPreparedContext)
	if err := requireSweepReconciliationRow(result); err != nil {
		return SweepRebroadcastAuthorization{}, err
	}
	return sweepRebroadcastAuthorizationFrom(
		state, reconciliation, lease, sweepBroadcastAttemptRow{
			ID:            attemptID,
			AttemptToken:  attemptToken,
			AttemptNumber: attemptNumber,
			Provider:      providerID,
		},
	)
}

func acceptSweepRebroadcast(
	tx *gorm.DB,
	state sweepBroadcastState,
	reconciliation sweepBroadcastReconciliationRow,
	attempt sweepBroadcastAttemptRow,
	providerHash string,
	now time.Time,
) error {
	if providerHash != state.Intent.TxHash {
		return ErrSweepReconciliationConflict
	}
	result := tx.Exec(`
		UPDATE evm_sweep_broadcast_attempts
		   SET status = 'accepted', provider_reference = ?,
		       safe_context = ?::jsonb, completed_at = ?, updated_at = ?
		 WHERE id = ? AND signed_transaction_intent_id = ?
		   AND evm_sweep_leg_execution_id = ? AND blockchain_id = ?
		   AND attempt_token = ? AND status = 'started'
		   AND reconciliation_case_id = ?
		   AND reconciliation_fencing_token = ?
	`, providerHash, sweepBroadcastAcceptedContext, now, now,
		attempt.ID, state.Intent.ID, state.Execution.ExecutionID,
		state.Session.BlockchainID, attempt.AttemptToken,
		reconciliation.ID, reconciliation.LeaseFence)
	if err := requireSweepReconciliationRow(result); err != nil {
		return err
	}
	return resolveSweepReconciliationCase(
		tx, state, reconciliation, sweepReconciliationRebroadcastResolution,
	)
}

var ErrNoLandedSweep = errors.New("no landed sweep leg to adopt")

// The chain holds the exact signed hash, not reverted: the leg goes back to broadcast and settles as usual.
// An escalated case is adopted too. No attempt is spent on a leg that has not landed.
func (s *ExecutionStore) AdoptLandedSweep(
	ctx context.Context,
	owner string,
	leaseDuration time.Duration,
	networkIDs []uuid.UUID,
) (uuid.UUID, error) {
	owner = strings.TrimSpace(owner)
	allowed, err := normalizeExecutionNetworks(networkIDs)
	if s == nil || s.db == nil || ctx == nil || err != nil ||
		!validSweepReconciliationOwner(owner) ||
		!validSweepReconciliationLeaseDuration(leaseDuration) {
		return uuid.Nil, ErrInvalidSweepReconciliation
	}
	var adopted uuid.UUID
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		expected, found, err := findLandedSweepCandidate(tx, allowed)
		if err != nil {
			return err
		}
		if !found {
			return ErrNoLandedSweep
		}
		locator, err := locateSweepBroadcast(tx, expected)
		if err != nil {
			return err
		}
		state, err := lockSweepBroadcastState(tx, s, locator, persistedEvidence)
		if err != nil {
			return err
		}
		// Another replica adopted or claimed it between the find and the locks.
		if state.Reconciliation == nil || state.Execution.Status != "reconciliation_required" ||
			!adoptableSweepCaseStatus(state.Reconciliation.Status) {
			return ErrNoLandedSweep
		}
		if !validSweepReconciliationRootState(state) ||
			verifySweepBroadcastEvidence(state) != nil {
			return ErrSweepReconciliationConflict
		}
		if state.Reconciliation.Status == "operator_attention" {
			if err := resolveEscalatedSweepReconciliationCase(tx, state, owner); err != nil {
				return err
			}
			adopted = state.Execution.ExecutionID
			return nil
		}
		reconciliation, err := claimReadySweepReconciliation(
			tx, state.Locator, *state.Reconciliation, owner, leaseDuration,
		)
		if err != nil {
			return err
		}
		if err := resolveSweepReconciliationCase(
			tx, state, reconciliation, sweepReconciliationObservedResolution,
		); err != nil {
			return err
		}
		adopted = state.Execution.ExecutionID
		return nil
	})
	if errors.Is(err, ErrNoLandedSweep) {
		return uuid.Nil, ErrNoLandedSweep
	}
	if err != nil {
		return uuid.Nil, normalizeSweepReconciliationError(err)
	}
	return adopted, nil
}

// "Landed" is the expiry exit's own test, so a leg is either adoptable or expirable, never both.
func findLandedSweepCandidate(
	tx *gorm.DB,
	networkIDs []uuid.UUID,
) (sweepBroadcastLocator, bool, error) {
	var locator sweepBroadcastLocator
	result := tx.Raw(`
		SELECT execution.id AS execution_id,
		       execution.evm_sweep_item_id AS item_id,
		       execution.session_id,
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
		   AND execution.blockchain_id = reconciliation.blockchain_id
		  JOIN evm_sweep_signed_transaction_intents AS intent
		    ON intent.id = reconciliation.signed_transaction_intent_id
		   AND intent.evm_sweep_leg_execution_id = execution.id
		  JOIN evm_sweep_nonce_allocations AS allocation
		    ON allocation.id = intent.evm_sweep_nonce_allocation_id
		   AND allocation.evm_sweep_leg_execution_id = execution.id
		  JOIN evm_sweep_broadcast_attempts AS root_attempt
		    ON root_attempt.id = reconciliation.broadcast_attempt_id
		   AND root_attempt.signed_transaction_intent_id = intent.id
		 WHERE reconciliation.blockchain_id IN ?
		   AND execution.status = 'reconciliation_required'
		   AND (
		       (reconciliation.status IN ('pending','retry')
		        AND reconciliation.next_attempt_at <= clock_timestamp()
		        AND reconciliation.attempt_count < reconciliation.max_attempts)
		       -- Invalid persisted evidence stays with the operator: it cannot say what landed.
		       OR (reconciliation.status = 'operator_attention'
		           AND reconciliation.attention_reason_code <> ?)
		   )
		   AND EXISTS (
		       SELECT 1
		         FROM chain_transactions AS landed
		        WHERE landed.blockchain_id = execution.blockchain_id
		          AND landed.tx_hash = intent.tx_hash
		          AND landed.state <> 'reverted'
		   )
		 ORDER BY reconciliation.created_at, reconciliation.id
		 LIMIT 1
	`, networkIDs, sweepReconciliationEvidenceInvalidCode).Scan(&locator)
	if result.Error != nil {
		return sweepBroadcastLocator{}, false,
			fmt.Errorf("find a landed sweep leg: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return sweepBroadcastLocator{}, false, nil
	}
	if !locator.valid() || locator.ReconciliationID == uuid.Nil {
		return sweepBroadcastLocator{}, false, ErrSweepReconciliationConflict
	}
	return locator, true, nil
}

// The only path that clears reconciliation state; never do it with a raw status update elsewhere.
func resolveSweepReconciliationCase(
	tx *gorm.DB,
	state sweepBroadcastState,
	reconciliation sweepBroadcastReconciliationRow,
	resolutionCode string,
) error {
	if reconciliation.LeaseOwner == nil ||
		(resolutionCode != sweepReconciliationObservedResolution &&
			resolutionCode != sweepReconciliationRebroadcastResolution) {
		return ErrSweepReconciliationConflict
	}
	now, err := sweepBroadcastDatabaseTime(tx)
	if err != nil {
		return err
	}
	if err := returnSweepLegToBroadcast(tx, state, now); err != nil {
		return err
	}
	result := tx.Exec(`
		UPDATE evm_sweep_reconciliation_cases
		   SET status = 'resolved', resolution_code = ?,
		       resolution_actor_id = lease_owner, resolved_at = ?,
		       lease_owner = NULL, lease_acquired_at = NULL,
		       lease_expires_at = NULL, updated_at = ?
		 WHERE id = ? AND status = 'running'
		   AND lease_owner = ? AND lease_fencing_token = ?
	`, resolutionCode, now, now, reconciliation.ID,
		*reconciliation.LeaseOwner, reconciliation.LeaseFence)
	return requireSweepReconciliationRow(result)
}

// No claim: an escalated case has no lease; its attention evidence stays on the resolved row.
func resolveEscalatedSweepReconciliationCase(
	tx *gorm.DB,
	state sweepBroadcastState,
	actor string,
) error {
	if state.Reconciliation == nil || !validSweepReconciliationOwner(actor) {
		return ErrSweepReconciliationConflict
	}
	now, err := sweepBroadcastDatabaseTime(tx)
	if err != nil {
		return err
	}
	if err := returnSweepLegToBroadcast(tx, state, now); err != nil {
		return err
	}
	result := tx.Exec(`
		UPDATE evm_sweep_reconciliation_cases
		   SET status = 'resolved', resolution_code = ?,
		       resolution_actor_id = ?, resolved_at = ?, updated_at = ?
		 WHERE id = ? AND status = 'operator_attention'
	`, sweepReconciliationObservedResolution, actor, now, now,
		state.Reconciliation.ID)
	return requireSweepReconciliationRow(result)
}

func returnSweepLegToBroadcast(
	tx *gorm.DB,
	state sweepBroadcastState,
	now time.Time,
) error {
	result := tx.Exec(`
		UPDATE evm_sweep_nonce_allocations
		   SET status = 'broadcast', broadcast_at = ?, updated_at = ?
		 WHERE id = ? AND nonce_state_id = ?
		   AND evm_sweep_leg_execution_id = ? AND blockchain_id = ?
		   AND allocation_fencing_token = ?
		   AND status = 'reconciliation_required'
	`, now, now, state.Allocation.ID, state.NonceState.ID,
		state.Execution.ExecutionID, state.Session.BlockchainID,
		state.Allocation.AllocationFence)
	if err := requireSweepReconciliationRow(result); err != nil {
		return err
	}
	result = tx.Exec(`
		UPDATE evm_sweep_leg_executions
		   SET status = 'broadcast', updated_at = ?
		 WHERE id = ? AND evm_sweep_item_id = ? AND session_id = ?
		   AND blockchain_id = ?
		   AND status = 'reconciliation_required'
	`, now, state.Execution.ExecutionID, state.Item.ItemID,
		state.Session.SessionID,
		state.Session.BlockchainID)
	return requireSweepReconciliationRow(result)
}

func adoptableSweepCaseStatus(status string) bool {
	return status == "pending" || status == "retry" || status == "operator_attention"
}

func renewLockedSweepReconciliationLease(
	tx *gorm.DB,
	reconciliation sweepBroadcastReconciliationRow,
	leaseDuration time.Duration,
) error {
	if reconciliation.LeaseOwner == nil {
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
	`, leaseDuration.Microseconds(), reconciliation.ID,
		*reconciliation.LeaseOwner, reconciliation.LeaseFence)
	return requireSweepReconciliationRow(result)
}

func sweepRebroadcastLocator(
	tx *gorm.DB,
	authorization SweepRebroadcastAuthorization,
) (sweepBroadcastLocator, error) {
	var root struct {
		AttemptID    uuid.UUID `gorm:"column:attempt_id"`
		AttemptToken uuid.UUID `gorm:"column:attempt_token"`
	}
	result := tx.Raw(`
		SELECT root_attempt.id AS attempt_id,
		       root_attempt.attempt_token
		  FROM evm_sweep_reconciliation_cases AS reconciliation
		  JOIN evm_sweep_broadcast_attempts AS root_attempt
		    ON root_attempt.id = reconciliation.broadcast_attempt_id
		   AND root_attempt.signed_transaction_intent_id =
		       reconciliation.signed_transaction_intent_id
		   AND root_attempt.evm_sweep_leg_execution_id =
		       reconciliation.evm_sweep_leg_execution_id
		   AND root_attempt.blockchain_id = reconciliation.blockchain_id
		 WHERE reconciliation.id = ?
		   AND reconciliation.blockchain_id = ?
		   AND reconciliation.evm_sweep_leg_execution_id = ?
		   AND reconciliation.signed_transaction_intent_id = ?
	`, authorization.CaseID,
		authorization.BlockchainID, authorization.ExecutionID,
		authorization.SignedTransactionIntentID).Scan(&root)
	if result.Error != nil {
		return sweepBroadcastLocator{},
			fmt.Errorf("locate EVM sweep rebroadcast root: %w", result.Error)
	}
	if result.RowsAffected != 1 || root.AttemptID == uuid.Nil ||
		root.AttemptToken == uuid.Nil {
		return sweepBroadcastLocator{}, ErrSweepReconciliationConflict
	}
	return sweepBroadcastLocator{
		ExecutionID:      authorization.ExecutionID,
		ItemID:           authorization.ItemID,
		SessionID:        authorization.SessionID,
		BlockchainID:     authorization.BlockchainID,
		ChainAssetID:     authorization.ChainAssetID,
		NonceStateID:     authorization.NonceStateID,
		AllocationID:     authorization.NonceAllocationID,
		IntentID:         authorization.SignedTransactionIntentID,
		AttemptID:        root.AttemptID,
		AttemptToken:     root.AttemptToken,
		ReconciliationID: authorization.CaseID,
	}, nil
}

func sweepRebroadcastMatchesState(
	state sweepBroadcastState,
	authorization SweepRebroadcastAuthorization,
) bool {
	if state.Reconciliation == nil ||
		state.Reconciliation.ID != authorization.CaseID ||
		state.Session.SessionID != authorization.SessionID ||
		state.Item.ItemID != authorization.ItemID ||
		state.Execution.ExecutionID != authorization.ExecutionID ||
		state.Session.BlockchainID != authorization.BlockchainID ||
		state.Session.ChainAssetID != authorization.ChainAssetID ||
		state.NonceState.ID != authorization.NonceStateID ||
		state.Allocation.ID != authorization.NonceAllocationID ||
		state.Intent.ID != authorization.SignedTransactionIntentID ||
		state.Execution.SourceAddress != authorization.SourceAddress ||
		state.Intent.TxHash != authorization.TxHash {
		return false
	}
	return state.Allocation.Nonce == formatSweepNonce(authorization.Nonce)
}

func sweepRebroadcastAuthorizationFrom(
	state sweepBroadcastState,
	reconciliation sweepBroadcastReconciliationRow,
	lease SweepReconciliationLease,
	attempt sweepBroadcastAttemptRow,
) (SweepRebroadcastAuthorization, error) {
	if reconciliation.LeaseOwner == nil {
		return SweepRebroadcastAuthorization{}, ErrSweepReconciliationConflict
	}
	authorization := SweepRebroadcastAuthorization{
		CaseID:                    reconciliation.ID,
		SessionID:                 state.Session.SessionID,
		ItemID:                    state.Item.ItemID,
		ExecutionID:               state.Execution.ExecutionID,
		BlockchainID:              state.Session.BlockchainID,
		ChainAssetID:              state.Session.ChainAssetID,
		NonceStateID:              state.NonceState.ID,
		NonceAllocationID:         state.Allocation.ID,
		SignedTransactionIntentID: state.Intent.ID,
		BroadcastAttemptID:        attempt.ID,
		BroadcastAttemptToken:     attempt.AttemptToken,
		SourceAddress:             state.Execution.SourceAddress,
		Nonce:                     lease.Nonce,
		TxHash:                    state.Intent.TxHash,
		ProviderID:                attempt.Provider,
		Owner:                     *reconciliation.LeaseOwner,
		ReconciliationFence:       reconciliation.LeaseFence,
		AttemptNumber:             attempt.AttemptNumber,
	}
	if !validSweepRebroadcastAuthorization(authorization) {
		return SweepRebroadcastAuthorization{}, ErrSweepReconciliationConflict
	}
	return authorization, nil
}

func startedSweepRebroadcastOutcome(
	state sweepBroadcastState,
	authorization SweepRebroadcastAuthorization,
) SweepReconciliationOutcome {
	return SweepReconciliationOutcome{
		Kind:               SweepReconciliationRebroadcastStarted,
		CaseID:             authorization.CaseID,
		BroadcastAttemptID: authorization.BroadcastAttemptID,
		AttemptNumber:      authorization.AttemptNumber,
		TxHash:             state.Intent.TxHash,
	}
}

func sweepRebroadcastOutcome(
	kind SweepReconciliationOutcomeKind,
	state sweepBroadcastState,
	attempt sweepBroadcastAttemptRow,
	code string,
) SweepReconciliationOutcome {
	return SweepReconciliationOutcome{
		Kind:               kind,
		CaseID:             attemptReconciliationID(attempt),
		BroadcastAttemptID: attempt.ID,
		AttemptNumber:      attempt.AttemptNumber,
		TxHash:             state.Intent.TxHash,
		Code:               code,
	}
}

func attemptReconciliationID(attempt sweepBroadcastAttemptRow) uuid.UUID {
	if attempt.ReconciliationID == nil {
		return uuid.Nil
	}
	return *attempt.ReconciliationID
}

func safeSweepAttemptCode(attempt sweepBroadcastAttemptRow) string {
	if attempt.SafeErrorCode == nil {
		return ""
	}
	return *attempt.SafeErrorCode
}

func liveSweepReconciliationLease(
	reconciliation sweepBroadcastReconciliationRow,
	lease SweepReconciliationLease,
) bool {
	return reconciliation.Status == "running" &&
		reconciliation.LeaseOwner != nil &&
		*reconciliation.LeaseOwner == lease.Owner &&
		reconciliation.LeaseFence == lease.FencingToken &&
		reconciliation.AttemptCount == lease.AttemptCount
}

// One identity per case fence, so a retried transaction cannot open a second attempt.
func deterministicSweepRebroadcastID(
	caseID uuid.UUID,
	fence int64,
	field string,
) uuid.UUID {
	return uuid.NewSHA1(
		caseID,
		[]byte(fmt.Sprintf("rebroadcast:%d:%s", fence, field)),
	)
}

func formatSweepNonce(nonce uint64) string {
	return fmt.Sprintf("%d", nonce)
}
