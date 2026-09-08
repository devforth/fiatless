package evmoutbound

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"fiatless/internal/dbclock"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

const observedReconciliationResolutionCode = "transaction_observed"

var (
	ErrInvalidObservedReconciliation  = errors.New("invalid observed EVM reconciliation")
	ErrObservedReconciliationConflict = errors.New("observed EVM reconciliation conflicts with persisted state")
)

type observedReconciliationState struct {
	caseRow   reconciliationRebroadcastCaseRow
	evidence  reconciliationEvidenceRow
	lifecycle reconciliationRebroadcastLifecycleRow
	holds     []reconciliationRebroadcastHoldRow
}

// ResolveObservedReconciliation records that an external lookup observed the
// immutable intent hash. It creates no send attempt and preserves both holds.
func (s *Store) ResolveObservedReconciliation(
	ctx context.Context,
	lease ReconciliationLease,
) error {
	if !validReconciliationLeaseToken(lease) {
		return ErrInvalidObservedReconciliation
	}

	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		state, err := lockObservedReconciliationState(tx, lease.CaseID)
		if err != nil {
			return err
		}

		switch state.caseRow.Status {
		case "resolved":
			return verifyObservedReconciliationReplay(tx, lease, state)
		case "running":
			if !liveReconciliationRebroadcastLease(state.caseRow, lease) {
				return ErrReconciliationLeaseLost
			}
			if !readyObservedReconciliation(state) {
				return ErrObservedReconciliationConflict
			}
		default:
			return ErrObservedReconciliationConflict
		}

		now, err := dbclock.Wall(tx)
		if err != nil {
			return err
		}
		if err := markObservedReconciliationNonce(tx, state, now); err != nil {
			return err
		}
		if err := markObservedReconciliationWithdrawal(tx, state, now); err != nil {
			return err
		}
		if err := resolveObservedReconciliationCase(tx, lease, now); err != nil {
			return err
		}
		return appendObservedReconciliationEvent(tx, state, now)
	})
	return normalizeObservedReconciliationError(err)
}

func lockObservedReconciliationState(
	tx *gorm.DB,
	caseID uuid.UUID,
) (observedReconciliationState, error) {
	caseRow, found, err := lockReconciliationRebroadcastCase(tx, caseID)
	if err != nil {
		return observedReconciliationState{}, err
	}
	if !found {
		return observedReconciliationState{}, ErrObservedReconciliationConflict
	}
	evidence, found, err := loadReconciliationEvidence(tx, caseID)
	if err != nil {
		return observedReconciliationState{}, err
	}
	if !found || !validReconciliationEvidence(evidence) ||
		!reconciliationRebroadcastCaseMatchesEvidence(caseRow, evidence) {
		return observedReconciliationState{}, ErrObservedReconciliationConflict
	}
	lifecycle, found, err := lockReconciliationRebroadcastLifecycle(tx, evidence)
	if err != nil {
		return observedReconciliationState{}, err
	}
	if !found || !validReconciliationRebroadcastLifecycle(lifecycle, caseRow, evidence) {
		return observedReconciliationState{}, ErrObservedReconciliationConflict
	}
	holds, err := lockReconciliationRebroadcastHolds(tx, caseRow, evidence)
	if err != nil {
		return observedReconciliationState{}, err
	}
	if !validReconciliationRebroadcastHolds(holds, caseRow, evidence) {
		return observedReconciliationState{}, ErrObservedReconciliationConflict
	}
	return observedReconciliationState{
		caseRow: caseRow, evidence: evidence, lifecycle: lifecycle, holds: holds,
	}, nil
}

func readyObservedReconciliation(state observedReconciliationState) bool {
	return state.lifecycle.NonceStatus == "reconciliation_required" &&
		state.lifecycle.WithdrawalStatus == "signing" &&
		state.lifecycle.WithdrawalTxHash == nil && state.lifecycle.WithdrawalBroadcast == nil
}

func markObservedReconciliationNonce(
	tx *gorm.DB,
	state observedReconciliationState,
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
	`, now, now, state.lifecycle.NonceAllocationID, state.evidence.WithdrawalID,
		state.evidence.BlockchainID, state.evidence.WithdrawalFencingToken)
	return requireObservedReconciliationRow(result, "mark observed EVM nonce broadcast", false)
}

func markObservedReconciliationWithdrawal(
	tx *gorm.DB,
	state observedReconciliationState,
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
	`, state.evidence.TxHash, now, now, state.evidence.WithdrawalID,
		state.evidence.ProjectID, state.evidence.BlockchainID, state.lifecycle.ChainAssetID,
		state.evidence.WithdrawalFencingToken)
	return requireObservedReconciliationRow(result, "mark observed EVM withdrawal broadcast", false)
}

func resolveObservedReconciliationCase(
	tx *gorm.DB,
	lease ReconciliationLease,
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
	`, observedReconciliationResolutionCode, lease.Owner, now, now,
		lease.CaseID, lease.Owner, lease.FencingToken)
	return requireObservedReconciliationRow(result, "resolve observed EVM reconciliation", true)
}

func appendObservedReconciliationEvent(
	tx *gorm.DB,
	state observedReconciliationState,
	now time.Time,
) error {
	payload, err := observedReconciliationPayload(state)
	if err != nil {
		return err
	}
	result := tx.Exec(`
		INSERT INTO outbox_events (
			id, project_id, deduplication_key, event_type, aggregate_type,
			aggregate_id, schema_version, payload, occurred_at, available_at, created_at
		) VALUES (?, ?, ?, 'withdrawal.broadcast', 'withdrawal', ?, 1,
		          ?::jsonb, ?, ?, ?)
	`, deterministicObservedReconciliationUUID("event", state.caseRow.CaseID, state.caseRow.Fence),
		state.evidence.ProjectID, withdrawalBroadcastEventKey(state.evidence.WithdrawalID),
		state.evidence.WithdrawalID.String(), string(payload), now, now, now)
	if result.Error != nil {
		return fmt.Errorf("append observed EVM withdrawal broadcast event: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrObservedReconciliationConflict
	}
	return nil
}

func verifyObservedReconciliationReplay(
	tx *gorm.DB,
	lease ReconciliationLease,
	state observedReconciliationState,
) error {
	caseRow, lifecycle := state.caseRow, state.lifecycle
	if caseRow.Fence != lease.FencingToken || caseRow.Owner != nil || caseRow.NextAttemptAt != nil ||
		caseRow.ResolutionCode == nil || *caseRow.ResolutionCode != observedReconciliationResolutionCode ||
		caseRow.ResolutionActorID == nil || *caseRow.ResolutionActorID != lease.Owner ||
		caseRow.ResolvedAt == nil || lifecycle.NonceStatus != "broadcast" ||
		lifecycle.NonceBroadcastAt == nil || lifecycle.WithdrawalStatus != "broadcast" ||
		lifecycle.WithdrawalLeaseOwner != nil || lifecycle.WithdrawalLeaseStart != nil ||
		lifecycle.WithdrawalLeaseEnd != nil || lifecycle.WithdrawalTxHash == nil ||
		*lifecycle.WithdrawalTxHash != state.evidence.TxHash || lifecycle.WithdrawalBroadcast == nil ||
		!lifecycle.WithdrawalBroadcast.Equal(*caseRow.ResolvedAt) {
		return ErrObservedReconciliationConflict
	}

	payload, err := observedReconciliationPayload(state)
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
	`, deterministicObservedReconciliationUUID("event", caseRow.CaseID, caseRow.Fence),
		state.evidence.ProjectID, withdrawalBroadcastEventKey(state.evidence.WithdrawalID),
		state.evidence.WithdrawalID.String(), string(payload), *caseRow.ResolvedAt,
		*caseRow.ResolvedAt, *caseRow.ResolvedAt).Scan(&exact)
	if query.Error != nil {
		return fmt.Errorf("verify observed EVM withdrawal broadcast event: %w", query.Error)
	}
	if !exact {
		return ErrObservedReconciliationConflict
	}
	return nil
}

func observedReconciliationPayload(state observedReconciliationState) ([]byte, error) {
	payload, err := json.Marshal(withdrawalBroadcastPayload{
		WithdrawalID:              state.evidence.WithdrawalID.String(),
		NetworkID:                 state.evidence.BlockchainID.String(),
		AssetID:                   state.lifecycle.ChainAssetID.String(),
		TxHash:                    state.evidence.TxHash,
		Status:                    "broadcast",
		BroadcastAttemptID:        state.evidence.OriginalBroadcastAttemptID.String(),
		SignedTransactionIntentID: state.evidence.SignedTransactionIntentID.String(),
	})
	if err != nil {
		return nil, errors.New("encode safe observed EVM withdrawal broadcast event")
	}
	return payload, nil
}

func deterministicObservedReconciliationUUID(kind string, caseID uuid.UUID, fence int64) uuid.UUID {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(fmt.Sprintf(
		"fiatless:evm:observed-reconciliation:%s:%d:%s", caseID, fence, kind,
	)))
}

func requireObservedReconciliationRow(result *gorm.DB, operation string, leaseLost bool) error {
	if result.Error != nil {
		return fmt.Errorf("%s: %w", operation, result.Error)
	}
	if result.RowsAffected != 1 {
		if leaseLost {
			return ErrReconciliationLeaseLost
		}
		return ErrObservedReconciliationConflict
	}
	return nil
}

func normalizeObservedReconciliationError(err error) error {
	if err == nil || errors.Is(err, ErrInvalidObservedReconciliation) ||
		errors.Is(err, ErrObservedReconciliationConflict) ||
		errors.Is(err, ErrReconciliationLeaseLost) {
		return err
	}
	var databaseError *pgconn.PgError
	if errors.As(err, &databaseError) {
		switch databaseError.Code {
		case "40001":
			return ErrReconciliationLeaseLost
		case "23503", "23505", "23514", "55000":
			return ErrObservedReconciliationConflict
		}
	}
	return err
}
