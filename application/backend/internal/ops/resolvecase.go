package ops

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// ErrCaseNotAwaitingOperator reports a case automation still owns; taking it
// away mid-flight is how two writers disagree about an outbound transaction.
var ErrCaseNotAwaitingOperator = errors.New("reconciliation case is not awaiting an operator")

// ErrCaseResolvedDifferently reports a case already terminal with another
// conclusion; a second operator's verdict must not overwrite the first.
var ErrCaseResolvedDifferently = errors.New("reconciliation case was already resolved differently")

// Resolutions an operator may record: the database allows
// operator_attention -> resolved | cancelled and nothing else.
const (
	CaseResolved  = "resolved"
	CaseCancelled = "cancelled"
)

// ResolveCaseRequest closes one reconciliation case. Every field is mandatory:
// the audit row is the only durable record of the human's conclusion.
type ResolveCaseRequest struct {
	CaseID uuid.UUID
	// Outcome is CaseResolved when the operator established what happened on
	// chain, or CaseCancelled when the case is being closed without one.
	Outcome string
	// Code is the short machine-readable conclusion, e.g.
	// "confirmed_on_chain" or "never_broadcast".
	Code     string
	Operator string
	Reason   string
}

// ResolveCaseResult describes the case as found and as left, so the CLI can
// print the state the operator closed rather than a bare "ok".
type ResolveCaseResult struct {
	CaseID          uuid.UUID
	ProjectID       uuid.UUID
	BlockchainID    uuid.UUID
	WithdrawalID    uuid.UUID
	Status          string
	ResolutionCode  string
	AttentionReason string
	AttentionSince  time.Time
	AuditEventID    uuid.UUID
	// AlreadyResolved reports that this exact resolution was already recorded;
	// re-running the command prints the original evidence.
	AlreadyResolved bool
}

// ResolveCase closes a reconciliation case that automation escalated to a
// human. The database allows exactly two transitions from operator_attention,
// resolved and cancelled, and refuses both unless resolution_audit_event_id
// points at an audit row of the same project. It does not move money: the
// withdrawal's status, reservation and postings stay owned by the outbound
// lane, which settles them from canonical evidence.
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

	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var current struct {
			ID                   uuid.UUID  `gorm:"column:id"`
			ProjectID            uuid.UUID  `gorm:"column:project_id"`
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
		// Locked for the whole transaction so the audit row describes the state
		// replaced and a worker cannot reclaim the case between read and write.
		found := tx.Raw(`
			SELECT id, project_id, blockchain_id, withdrawal_id,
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
			// Idempotent replay: the same conclusion by the same operator is the
			// command having already run, not a conflict.
			if current.Status == request.Outcome &&
				derefString(current.ResolutionCode) == strings.TrimSpace(request.Code) &&
				derefString(current.ResolutionActorID) == strings.TrimSpace(request.Operator) {
				result = ResolveCaseResult{
					CaseID: current.ID, ProjectID: current.ProjectID,
					BlockchainID: current.BlockchainID, WithdrawalID: current.WithdrawalID,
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
			ProjectID:  &current.ProjectID,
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

		// Same transaction as the audit row, fenced on the status it was read at:
		// a worker that reclaimed the case in between must lose this write.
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

		result = ResolveCaseResult{
			CaseID: current.ID, ProjectID: current.ProjectID,
			BlockchainID: current.BlockchainID, WithdrawalID: current.WithdrawalID,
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
