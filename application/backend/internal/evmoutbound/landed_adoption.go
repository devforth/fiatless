package evmoutbound

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/quarantine"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

var ErrNothingLanded = errors.New("no EVM withdrawal in reconciliation has landed")

// Attention codes whose persisted evidence cannot say what landed; those stay with the operator.
var unadoptableAttentionCodes = []string{reconciliationInvalidCode, "invalid_prepared_evidence"}

// The chain holds the exact signed hash, not reverted: the payout goes to broadcast and settles as usual.
// An escalated case is adopted too, its resolution audited as the schema demands; one closed by hand stays closed.
func (s *Store) AdoptLandedWithdrawal(
	ctx context.Context,
	owner string,
	leaseDuration time.Duration,
	networkIDs []uuid.UUID,
) (uuid.UUID, error) {
	allowed, err := normalizeReconciliationNetworkAllowlist(networkIDs)
	if err != nil {
		return uuid.Nil, err
	}
	owner = strings.TrimSpace(owner)
	if s == nil || s.db == nil || ctx == nil || !validReconciliationOwner(owner) ||
		!validReconciliationLeaseDuration(leaseDuration) {
		return uuid.Nil, ErrInvalidReconciliationWork
	}
	var adopted uuid.UUID
	var poisoned *quarantine.Item
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		caseID, blockchainID, found, err := findLandedWithdrawalCase(tx, allowed)
		if err != nil {
			return err
		}
		if !found {
			return ErrNothingLanded
		}
		poisoned = &quarantine.Item{Lane: quarantine.Reconciliation, ID: caseID, BlockchainID: blockchainID}
		state, err := lockObservedReconciliationState(tx, caseID)
		if err != nil {
			return err
		}
		if !readyObservedReconciliation(state) {
			return ErrNothingLanded
		}
		switch state.caseRow.Status {
		case "pending", "retry":
			claimed, err := claimReadyReconciliation(tx, caseID, owner, leaseDuration)
			if err != nil {
				return err
			}
			// The broadcast event is keyed by the fence that resolves the case.
			state.caseRow.Fence = claimed.Fence
			lease := ReconciliationLease{
				CaseID: caseID, Owner: claimed.Owner, FencingToken: claimed.Fence,
			}
			if err := applyObservedReconciliation(tx, state, func(now time.Time) error {
				return resolveObservedReconciliationCase(tx, lease, now)
			}); err != nil {
				return err
			}
		case "operator_attention":
			if err := applyObservedReconciliation(tx, state, func(now time.Time) error {
				return resolveEscalatedLandedCase(tx, state, owner, now)
			}); err != nil {
				return err
			}
		case "resolved", "cancelled":
			if err := applyObservedReconciliation(tx, state, func(time.Time) error { return nil }); err != nil {
				return err
			}
		default:
			return ErrNothingLanded
		}
		adopted = state.evidence.WithdrawalID
		return quarantine.Clear(tx, quarantine.Reconciliation, nil, caseID)
	})
	err = failReconciliationCase(s.db.WithContext(ctx), poisoned, "landed_adoption_refused", err)
	if errors.Is(err, ErrNothingLanded) {
		return uuid.Nil, ErrNothingLanded
	}
	if err != nil {
		return uuid.Nil, normalizeObservedReconciliationError(err)
	}
	return adopted, nil
}

// "Landed" is settlement's own test: the exact intent hash, in any state but reverted. Driven by the payout and its
// allocation, so a case closed by hand before the bytes landed does not strand it.
func findLandedWithdrawalCase(tx *gorm.DB, networkIDs []uuid.UUID) (uuid.UUID, uuid.UUID, bool, error) {
	var row struct {
		CaseID       uuid.UUID `gorm:"column:case_id"`
		BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
	}
	result := tx.Raw(`
		SELECT reconciliation.id AS case_id, reconciliation.blockchain_id
		  FROM withdrawals AS withdrawal
		  JOIN signed_transaction_intents AS intent
		    ON intent.withdrawal_id = withdrawal.id
		   AND intent.blockchain_id = withdrawal.blockchain_id
		  JOIN evm_nonce_allocations AS allocation
		    ON allocation.id = intent.evm_nonce_allocation_id
		   AND allocation.withdrawal_id = withdrawal.id
		   AND allocation.blockchain_id = withdrawal.blockchain_id
		  JOIN outbound_reconciliation_cases AS reconciliation
		    ON reconciliation.signed_transaction_intent_id = intent.id
		   AND reconciliation.withdrawal_id = withdrawal.id
		   AND reconciliation.blockchain_id = withdrawal.blockchain_id
		 WHERE intent.protocol = 'evm'
		   AND withdrawal.blockchain_id IN ?
		   AND withdrawal.status = 'signing'
		   AND allocation.status = 'reconciliation_required'
		   AND COALESCE(reconciliation.attention_reason_code, '') NOT IN ?
		   AND `+quarantine.Filter("reconciliation.id", "", quarantine.Reconciliation)+`
		   AND (
		       (reconciliation.status IN ('pending', 'retry')
		        AND reconciliation.next_attempt_at <= clock_timestamp()
		        AND reconciliation.attempt_count < reconciliation.max_attempts)
		       OR reconciliation.status IN ('operator_attention', 'resolved', 'cancelled')
		   )
		   AND EXISTS (
		       SELECT 1
		         FROM chain_transactions AS landed
		        WHERE landed.blockchain_id = intent.blockchain_id
		          AND landed.tx_hash = intent.tx_hash
		          AND landed.state <> 'reverted'
		   )
		 ORDER BY reconciliation.created_at, reconciliation.id
		 LIMIT 1
		 FOR UPDATE OF reconciliation SKIP LOCKED
	`, networkIDs, unadoptableAttentionCodes).Scan(&row)
	if result.Error != nil {
		return uuid.Nil, uuid.Nil, false, fmt.Errorf("find a landed EVM withdrawal: %w", result.Error)
	}
	return row.CaseID, row.BlockchainID, result.RowsAffected == 1 && row.CaseID != uuid.Nil, nil
}

func resolveEscalatedLandedCase(
	tx *gorm.DB,
	state observedReconciliationState,
	actor string,
	now time.Time,
) error {
	before, err := json.Marshal(map[string]any{
		"status":                state.caseRow.Status,
		"attention_reason_code": derefString(state.caseRow.AttentionReasonCode),
		"attempt_count":         state.caseRow.AttemptCount,
		"last_safe_error_code":  derefString(state.caseRow.LastSafeErrorCode),
	})
	if err != nil {
		return err
	}
	after, err := json.Marshal(map[string]any{
		"status": "resolved", "resolution_code": observedReconciliationResolutionCode,
	})
	if err != nil {
		return err
	}
	metadata, err := json.Marshal(map[string]any{
		"blockchain_id":                state.evidence.BlockchainID.String(),
		"withdrawal_id":                state.evidence.WithdrawalID.String(),
		"signed_transaction_intent_id": state.evidence.SignedTransactionIntentID.String(),
		"tx_hash":                      state.evidence.TxHash,
	})
	if err != nil {
		return err
	}
	auditID := deterministicObservedReconciliationUUID("audit", state.caseRow.CaseID, state.caseRow.Fence)
	audit := tx.Exec(`
		INSERT INTO audit_events (
			id, actor_type, actor_id, action, target_type, target_id,
			before_state, after_state, metadata, occurred_at
		) VALUES (?, 'worker', ?, 'outbound_reconciliation_case.adopted_landed_transaction',
		          'outbound_reconciliation_case', ?, ?::jsonb, ?::jsonb, ?::jsonb, ?)
	`, auditID, actor, state.caseRow.CaseID.String(), string(before), string(after),
		string(metadata), now)
	if audit.Error != nil {
		return fmt.Errorf("audit the adopted EVM withdrawal: %w", audit.Error)
	}
	result := tx.Exec(`
		UPDATE outbound_reconciliation_cases
		   SET status = 'resolved', resolution_code = ?, resolution_actor_id = ?,
		       resolution_audit_event_id = ?, resolved_at = ?, updated_at = ?
		 WHERE id = ? AND status = 'operator_attention'
	`, observedReconciliationResolutionCode, actor, auditID, now, now, state.caseRow.CaseID)
	return requireObservedReconciliationRow(result, "resolve escalated EVM reconciliation", true)
}

func derefString(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}
