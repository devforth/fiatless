package evmoutbound

import (
	"context"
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

// Creates no send attempt and preserves both holds.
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
		default:
			return ErrObservedReconciliationConflict
		}
		return applyObservedReconciliation(tx, state, func(now time.Time) error {
			return resolveObservedReconciliationCase(tx, lease, now)
		})
	})
	return normalizeObservedReconciliationError(err)
}

// The payout and its nonce go to broadcast on the exact signed hash; resolveCase closes the case.
func applyObservedReconciliation(
	tx *gorm.DB,
	state observedReconciliationState,
	resolveCase func(time.Time) error,
) error {
	if !readyObservedReconciliation(state) {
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
	if err := resolveCase(now); err != nil {
		return err
	}
	return appendObservedReconciliationEvent(tx, state, now)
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
		   AND blockchain_id = ?
		   AND chain_asset_id = ?
		   AND status = 'signing'
		   AND lease_fencing_token = ?
		   AND tx_hash IS NULL
		   AND broadcast_at IS NULL
	`, state.evidence.TxHash, now, now, state.evidence.WithdrawalID,
		state.evidence.BlockchainID, state.lifecycle.ChainAssetID,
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
	result := insertWithdrawalBroadcastEvent(tx,
		deterministicObservedReconciliationUUID("event", state.caseRow.CaseID, state.caseRow.Fence),
		state.evidence.WithdrawalID, now)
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

	exact, err := withdrawalBroadcastEventReplayed(tx,
		deterministicObservedReconciliationUUID("event", caseRow.CaseID, caseRow.Fence),
		state.evidence.WithdrawalID, *caseRow.ResolvedAt)
	if err != nil {
		return fmt.Errorf("verify observed EVM withdrawal broadcast event: %w", err)
	}
	if !exact {
		return ErrObservedReconciliationConflict
	}
	return nil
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
