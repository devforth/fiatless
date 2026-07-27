package evmsweep

import (
	"bytes"
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// ApplySweepReconciliationObservation applies one bounded provider observation
// of the exact persisted transaction to its fenced reconciliation case. It
// never rebuilds, re-signs, or sends.
//
// An exact on-chain match resolves the case and returns the immutable
// transaction to the broadcast lifecycle. A different observed transaction
// escalates to terminal operator attention. A drifted pending nonce schedules a
// bounded retry. Only an exact pending nonce opens one reconciliation-owned
// started attempt and returns the authorization that
// RebroadcastSweepReconciliation must re-lock before any send.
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
		state, err := lockSweepBroadcastState(tx, s, locator, false)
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

		// A current-fence attempt exists only when this exact lease already
		// authorized a rebroadcast. Replay returns that same durable evidence
		// instead of opening a second attempt for one signed transaction.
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

// RebroadcastSweepReconciliation re-locks the exact authorized evidence and
// sends the same persisted bytes. It never re-signs and never chooses a new
// nonce.
//
// The pending-nonce callback is a final pre-send gate: any drift or error is
// recorded as a proven no-send rejection. Only an exact nonce reaches the raw
// send callback, whose failure or hash drift is always ambiguous and remains
// reconciliation-owned.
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
		state, err := lockSweepBroadcastState(tx, s, locator, false)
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

		// The accepted transition must prove a live fenced callback, so the
		// case lease is renewed before the first external call.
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
			// No callback ever reached the network, so this is durable proof of
			// a no-send rejection rather than an ambiguous outcome.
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

	// The exact bytes may already be on the network. Persist that uncertainty
	// on a fresh context so a cancelled or failed commit cannot erase it.
	if sendEntered {
		cleanupContext, cancel := context.WithTimeout(
			context.WithoutCancel(ctx),
			sweepBroadcastPersistenceTimeout,
		)
		defer cancel()
		cleanupOutcome, cleanupErr := s.cleanupSweepRebroadcast(
			cleanupContext, authorization, retryDelay,
		)
		if cleanupErr == nil {
			return cleanupOutcome, nil
		}
	}
	return SweepReconciliationOutcome{}, normalizeSweepReconciliationError(err)
}

// cleanupSweepRebroadcast records an unknown send outcome for the exact
// authorized attempt after its owning transaction failed to commit.
func (s *ExecutionStore) cleanupSweepRebroadcast(
	ctx context.Context,
	authorization SweepRebroadcastAuthorization,
	retryDelay time.Duration,
) (SweepReconciliationOutcome, error) {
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
		state, err := lockSweepBroadcastState(tx, s, locator, false)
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
			outcome = sweepRebroadcastOutcome(
				SweepReconciliationRebroadcastAmbiguous, state, *attempt,
				safeSweepAttemptCode(*attempt),
			)
			return nil
		}
		if reconciliation.Status != "running" ||
			reconciliation.LeaseOwner == nil ||
			*reconciliation.LeaseOwner != authorization.Owner ||
			reconciliation.LeaseFence != authorization.ReconciliationFence {
			return ErrSweepReconciliationLeaseLost
		}
		if err := terminalizeSweepRebroadcastAttempt(
			tx, *attempt, "ambiguous", sweepReconciliationSendAmbiguousCode,
		); err != nil {
			return err
		}
		if _, _, err := finishRunningSweepReconciliation(
			tx, reconciliation, retryDelay, sweepReconciliationSendAmbiguousCode,
		); err != nil {
			return err
		}
		outcome = sweepRebroadcastOutcome(
			SweepReconciliationRebroadcastAmbiguous, state, *attempt,
			sweepReconciliationSendAmbiguousCode,
		)
		return nil
	})
	if err != nil {
		return SweepReconciliationOutcome{},
			normalizeSweepReconciliationError(err)
	}
	return outcome, nil
}

// openSweepRebroadcastAttempt persists one reconciliation-owned started attempt
// before any send authorization leaves the database.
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
	// The insert guard requires the attempt number to equal both the claim
	// attempt count and the lease fence, so they must already agree.
	if reconciliation.AttemptCount != int(reconciliation.LeaseFence) {
		return SweepRebroadcastAuthorization{}, ErrSweepReconciliationConflict
	}
	attemptNumber := reconciliation.AttemptCount + 1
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

// acceptSweepRebroadcast records the only accepted rebroadcast result: the
// exact persisted hash, its shared nonce ownership, and the resolved case.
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

// resolveSweepReconciliationCase returns one exact signed transaction to the
// broadcast lifecycle and closes its case. Terminal reconciliation state is
// never cleared by a raw status update elsewhere.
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
		   AND project_id = ? AND blockchain_id = ?
		   AND status = 'reconciliation_required'
	`, now, state.Execution.ExecutionID, state.Item.ItemID,
		state.Session.SessionID, state.Session.ProjectID,
		state.Session.BlockchainID)
	if err := requireSweepReconciliationRow(result); err != nil {
		return err
	}
	result = tx.Exec(`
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

// renewLockedSweepReconciliationLease extends the already-locked live lease of
// the exact current owner and fence.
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

// sweepRebroadcastLocator resolves the immutable root attempt of an authorized
// case so the shared locked evidence shape can be rebuilt.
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
		   AND reconciliation.project_id = ?
		   AND reconciliation.blockchain_id = ?
		   AND reconciliation.evm_sweep_leg_execution_id = ?
		   AND reconciliation.signed_transaction_intent_id = ?
	`, authorization.CaseID, authorization.ProjectID,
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
		ProjectID:        authorization.ProjectID,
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
		state.Session.ProjectID != authorization.ProjectID ||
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
		ProjectID:                 state.Session.ProjectID,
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

// deterministicSweepRebroadcastID keeps one identity per case fence so a
// retried transaction cannot open a second attempt for the same claim.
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
