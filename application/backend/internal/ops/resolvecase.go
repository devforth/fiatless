package ops

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/quarantine"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

var ErrCaseNotAwaitingOperator = errors.New("reconciliation case is not awaiting an operator")

var ErrCaseResolvedDifferently = errors.New("reconciliation case was already resolved differently")

// The database allows operator_attention -> resolved | cancelled only.
const (
	CaseResolved  = "resolved"
	CaseCancelled = "cancelled"

	resolveCaseConsoleAction = "admin_console.cases.resolve"
)

// Why the resolve door refused.
const (
	CaseNotAwaitingOperator = "case_not_awaiting_operator"
	CaseResolvedDifferently = "case_resolved_differently"
)

type ResolveCaseRequest struct {
	CaseID   uuid.UUID
	Outcome  string
	Code     string
	Operator string
	Reason   string
	// The console's: the audit row it wrote before calling names the person. A Go caller without one is the person.
	ConsoleAuditEventID uuid.UUID
}

// The door's answer; a repeat of the same resolution answers the first one's audit event.
type ResolveCaseResult struct {
	CaseID              uuid.UUID `json:"case_id"`
	BlockchainID        uuid.UUID `json:"network_id"`
	WithdrawalID        uuid.UUID `json:"payout_id"`
	Status              string    `json:"status"`
	ResolutionCode      string    `json:"code"`
	AttentionReason     string    `json:"-"`
	AttentionSince      time.Time `json:"-"`
	AuditEventID        uuid.UUID `json:"audit_event_id"`
	ConsoleAuditEventID uuid.UUID `json:"console_audit_event_id"`
	By                  string    `json:"by"`
	At                  time.Time `json:"at"`
	AlreadyResolved     bool      `json:"-"`
}

// Moves no money: the outbound lane still settles the withdrawal from canonical evidence.
func ResolveCase(ctx context.Context, db *gorm.DB, request ResolveCaseRequest) (ResolveCaseResult, error) {
	var result ResolveCaseResult
	if db == nil || ctx == nil {
		return result, errors.New("resolve case requires a database and context")
	}
	if request.CaseID == uuid.Nil {
		return result, fmt.Errorf("%w: a reconciliation case id is required", ErrInvalidConsoleDoor)
	}
	if request.Outcome != CaseResolved && request.Outcome != CaseCancelled {
		return result, fmt.Errorf("%w: outcome must be %q or %q, got %.100q", ErrInvalidConsoleDoor,
			CaseResolved, CaseCancelled, request.Outcome)
	}
	code := strings.TrimSpace(request.Code)
	if !printableText(code) {
		return result, fmt.Errorf("%w: code must be 1 to 200 printable characters", ErrInvalidConsoleDoor)
	}
	operator, reason := strings.TrimSpace(request.Operator), strings.TrimSpace(request.Reason)
	if refusal := auditTextRefusal(operator, reason, 200); refusal != "" {
		return result, fmt.Errorf("%w: %s", ErrInvalidConsoleDoor, refusal)
	}
	auditAction := "outbound_reconciliation_case." + request.Outcome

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
			return fmt.Errorf("%w: reconciliation case %s", ErrConsoleDoorNotFound, request.CaseID)
		}
		door := ConsoleDoor{Operator: operator, Reason: reason, ConsoleAuditEventID: request.ConsoleAuditEventID}
		person := operator
		if request.ConsoleAuditEventID != uuid.Nil {
			var err error
			if person, err = consoleDoorActor(tx, resolveCaseConsoleAction, current.ID.String(), door,
				map[string]any{"outcome": request.Outcome, "code": code, "reason": reason}, auditAction); err != nil {
				return err
			}
		}

		if current.Status == CaseResolved || current.Status == CaseCancelled {
			if current.Status == request.Outcome && derefString(current.ResolutionCode) == code &&
				derefString(current.ResolutionActorID) == person {
				result = ResolveCaseResult{
					CaseID: current.ID, BlockchainID: current.BlockchainID, WithdrawalID: current.WithdrawalID,
					Status: current.Status, ResolutionCode: code, AttentionReason: derefString(current.AttentionReasonCode),
					ConsoleAuditEventID: request.ConsoleAuditEventID, By: person, AlreadyResolved: true,
				}
				if current.AttentionRequestedAt != nil {
					result.AttentionSince = *current.AttentionRequestedAt
				}
				if current.ResolvedAt != nil {
					result.At = current.ResolvedAt.UTC()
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

		entry := auditEntry{
			Action:     auditAction,
			TargetType: "outbound_reconciliation_case",
			TargetID:   current.ID.String(),
			Before: map[string]any{
				"status":                current.Status,
				"attention_reason_code": derefString(current.AttentionReasonCode),
				"attempt_count":         current.AttemptCount,
				"last_safe_error_code":  derefString(current.LastSafeErrorCode),
				"reason_code":           current.ReasonCode,
			},
			After: map[string]any{"status": request.Outcome, "resolution_code": code},
			Metadata: map[string]any{
				"blockchain_id":                current.BlockchainID.String(),
				"withdrawal_id":                current.WithdrawalID.String(),
				"signed_transaction_intent_id": current.IntentID.String(),
				"generation":                   current.Generation,
			},
		}
		var answer DoorAnswer
		if request.ConsoleAuditEventID != uuid.Nil {
			var err error
			if answer, err = recordDoorAudit(tx, door, person, entry); err != nil {
				return err
			}
		} else {
			entry.Operator, entry.Metadata["reason"] = person, reason
			id, err := recordAuditTx(tx, entry)
			if err != nil {
				return err
			}
			answer = DoorAnswer{AuditEventID: id, By: person}
		}

		// Fenced on the status read above: a worker that reclaimed the case in between must lose.
		var resolvedAt time.Time
		resolved := tx.Raw(`
			UPDATE outbound_reconciliation_cases
			   SET status = ?,
			       resolution_code = ?,
			       resolution_actor_id = ?,
			       resolution_audit_event_id = ?,
			       resolved_at = clock_timestamp(),
			       updated_at = clock_timestamp()
			 WHERE id = ? AND status = 'operator_attention'
			RETURNING resolved_at
		`, request.Outcome, code, person, answer.AuditEventID, current.ID).Scan(&resolvedAt)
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
			Status: request.Outcome, ResolutionCode: code, AttentionReason: derefString(current.AttentionReasonCode),
			AuditEventID: answer.AuditEventID, ConsoleAuditEventID: request.ConsoleAuditEventID, By: person,
			At: resolvedAt.UTC(),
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
