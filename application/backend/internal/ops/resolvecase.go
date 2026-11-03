package ops

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"fiatless/internal/quarantine"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

var ErrCaseNotAwaitingOperator = errors.New("reconciliation case is not awaiting an operator")

var ErrCaseResolvedDifferently = errors.New("reconciliation case was already resolved differently")

// The database allows operator_attention -> resolved | cancelled only.
const (
	CaseResolved  = "resolved"
	CaseCancelled = "cancelled"
)

type ResolveCaseRequest struct {
	CaseID   uuid.UUID
	Outcome  string
	Code     string
	Operator string
	Reason   string
}

type ResolveCaseResult struct {
	CaseID          uuid.UUID
	BlockchainID    uuid.UUID
	WithdrawalID    uuid.UUID
	Status          string
	ResolutionCode  string
	AttentionReason string
	AttentionSince  time.Time
	AuditEventID    uuid.UUID
	AlreadyResolved bool
}

// Moves no money: the outbound lane still settles the withdrawal from canonical evidence.
func ResolveCase(ctx context.Context, db *gorm.DB, request ResolveCaseRequest) (ResolveCaseResult, error) {
	var result ResolveCaseResult
	if db == nil || ctx == nil {
		return result, errors.New("resolve case requires a database and context")
	}
	if request.CaseID == uuid.Nil {
		return result, errors.New("resolve case requires a reconciliation case id")
	}
	if request.Outcome != CaseResolved && request.Outcome != CaseCancelled {
		return result, fmt.Errorf("resolve case outcome must be %q or %q, got %q",
			CaseResolved, CaseCancelled, request.Outcome)
	}
	if strings.TrimSpace(request.Code) == "" {
		return result, errors.New("resolve case requires a resolution code")
	}
	if strings.TrimSpace(request.Operator) == "" || strings.TrimSpace(request.Reason) == "" {
		return result, errors.New("resolve case requires both an operator and a reason")
	}
	operator, reason := strings.TrimSpace(request.Operator), strings.TrimSpace(request.Reason)
	if refusal := auditTextRefusal(operator, reason, 200); refusal != "" {
		return result, errors.New("resolve case: " + refusal)
	}

	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var current struct {
			ID                   uuid.UUID  `gorm:"column:id"`
			BlockchainID         uuid.UUID  `gorm:"column:blockchain_id"`
			WithdrawalID         uuid.UUID  `gorm:"column:withdrawal_id"`
			IntentID             uuid.UUID  `gorm:"column:signed_transaction_intent_id"`
			Generation           int64      `gorm:"column:generation"`
			Status               string     `gorm:"column:status"`
			ReasonCode           string     `gorm:"column:reason_code"`
			AttemptCount         int        `gorm:"column:attempt_count"`
			LastSafeErrorCode    *string    `gorm:"column:last_safe_error_code"`
			AttentionReasonCode  *string    `gorm:"column:attention_reason_code"`
			AttentionRequestedAt *time.Time `gorm:"column:attention_requested_at"`
			ResolutionCode       *string    `gorm:"column:resolution_code"`
			ResolutionActorID    *string    `gorm:"column:resolution_actor_id"`
			ResolutionAuditEvent *uuid.UUID `gorm:"column:resolution_audit_event_id"`
			ResolvedAt           *time.Time `gorm:"column:resolved_at"`
		}
		// Locked for the transaction so the audit describes the replaced state and a worker cannot reclaim the case.
		found := tx.Raw(`
			SELECT id, blockchain_id, withdrawal_id,
			       signed_transaction_intent_id, generation, status, reason_code,
			       attempt_count, last_safe_error_code,
			       attention_reason_code, attention_requested_at,
			       resolution_code, resolution_actor_id, resolution_audit_event_id,
			       resolved_at
			  FROM outbound_reconciliation_cases
			 WHERE id = ?
			   FOR UPDATE
		`, request.CaseID).Scan(&current)
		if found.Error != nil {
			return fmt.Errorf("load reconciliation case: %w", found.Error)
		}
		if found.RowsAffected != 1 {
			return fmt.Errorf("reconciliation case %s does not exist", request.CaseID)
		}

		if current.Status == CaseResolved || current.Status == CaseCancelled {
			if current.Status == request.Outcome &&
				derefString(current.ResolutionCode) == strings.TrimSpace(request.Code) &&
				derefString(current.ResolutionActorID) == strings.TrimSpace(request.Operator) {
				result = ResolveCaseResult{
					CaseID: current.ID, BlockchainID: current.BlockchainID, WithdrawalID: current.WithdrawalID,
					Status: current.Status, ResolutionCode: derefString(current.ResolutionCode),
					AttentionReason: derefString(current.AttentionReasonCode),
					AlreadyResolved: true,
				}
				if current.AttentionRequestedAt != nil {
					result.AttentionSince = *current.AttentionRequestedAt
				}
				if current.ResolutionAuditEvent != nil {
					result.AuditEventID = *current.ResolutionAuditEvent
				}
				return nil
			}
			return fmt.Errorf("%w: %s is %s as %q by %q", ErrCaseResolvedDifferently,
				current.ID, current.Status, derefString(current.ResolutionCode),
				derefString(current.ResolutionActorID))
		}
		if current.Status != "operator_attention" {
			return fmt.Errorf("%w: %s is %s — automation still owns it",
				ErrCaseNotAwaitingOperator, current.ID, current.Status)
		}

		auditID, err := recordAuditTx(tx, auditEntry{
			Operator:   strings.TrimSpace(request.Operator),
			Action:     "outbound_reconciliation_case." + request.Outcome,
			TargetType: "outbound_reconciliation_case",
			TargetID:   current.ID.String(),
			Before: map[string]any{
				"status":                current.Status,
				"attention_reason_code": derefString(current.AttentionReasonCode),
				"attempt_count":         current.AttemptCount,
				"last_safe_error_code":  derefString(current.LastSafeErrorCode),
				"reason_code":           current.ReasonCode,
			},
			After: map[string]any{
				"status":          request.Outcome,
				"resolution_code": strings.TrimSpace(request.Code),
			},
			Metadata: map[string]any{
				"reason":                       strings.TrimSpace(request.Reason),
				"blockchain_id":                current.BlockchainID.String(),
				"withdrawal_id":                current.WithdrawalID.String(),
				"signed_transaction_intent_id": current.IntentID.String(),
				"generation":                   current.Generation,
			},
		})
		if err != nil {
			return err
		}

		// Fenced on the status read above: a worker that reclaimed the case in between must lose.
		resolved := tx.Exec(`
			UPDATE outbound_reconciliation_cases
			   SET status = ?,
			       resolution_code = ?,
			       resolution_actor_id = ?,
			       resolution_audit_event_id = ?,
			       resolved_at = clock_timestamp(),
			       updated_at = clock_timestamp()
			 WHERE id = ? AND status = 'operator_attention'
		`, request.Outcome, strings.TrimSpace(request.Code), strings.TrimSpace(request.Operator),
			auditID, current.ID)
		if resolved.Error != nil {
			return fmt.Errorf("resolve reconciliation case: %w", resolved.Error)
		}
		if resolved.RowsAffected != 1 {
			return fmt.Errorf("%w: %s", ErrCaseNotAwaitingOperator, current.ID)
		}
		if err := quarantine.End(tx, quarantine.Reconciliation, current.ID); err != nil {
			return err
		}

		result = ResolveCaseResult{
			CaseID: current.ID, BlockchainID: current.BlockchainID, WithdrawalID: current.WithdrawalID,
			Status: request.Outcome, ResolutionCode: strings.TrimSpace(request.Code),
			AttentionReason: derefString(current.AttentionReasonCode),
			AuditEventID:    auditID,
		}
		if current.AttentionRequestedAt != nil {
			result.AttentionSince = *current.AttentionRequestedAt
		}
		return nil
	})
	if err != nil {
		return ResolveCaseResult{}, err
	}
	return result, nil
}
