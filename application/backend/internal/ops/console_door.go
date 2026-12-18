package ops

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

var (
	ErrInvalidConsoleDoor  = errors.New("invalid console door request")
	ErrConsoleDoorNotFound = errors.New("no such record")
)

// Nothing changed: the record is not in a state the door may change.
type DoorRefusal struct {
	Code    string
	Message string
}

func (r *DoorRefusal) Error() string { return r.Code + ": " + r.Message }

// What every console door sends: the API key that called, the person's reason, and the audit row the console wrote
// before calling, which names the person.
type ConsoleDoor struct {
	Operator            string
	Reason              string
	ConsoleAuditEventID uuid.UUID
}

// Who acted and when, as each console door answers.
type DoorAnswer struct {
	AuditEventID        uuid.UUID `json:"audit_event_id"`
	ConsoleAuditEventID uuid.UUID `json:"console_audit_event_id"`
	By                  string    `json:"by"`
	At                  time.Time `json:"at"`
}

func (door ConsoleDoor) checked() (ConsoleDoor, error) {
	door.Operator, door.Reason = strings.TrimSpace(door.Operator), strings.TrimSpace(door.Reason)
	if door.Operator == "" || door.ConsoleAuditEventID == uuid.Nil {
		return door, fmt.Errorf("%w: an operator and a console audit event are required", ErrInvalidConsoleDoor)
	}
	if refusal := auditTextRefusal(door.Operator, door.Reason, 200); refusal != "" {
		return door, fmt.Errorf("%w: %s", ErrInvalidConsoleDoor, refusal)
	}
	return door, nil
}

// The console writes this row as fiatless_admin right before it calls: it must record this very decision, fresh, and
// back one change only (the backend's own row of the change names it).
func ConsoleDoorActor(
	tx *gorm.DB, consoleAction, targetID string, door ConsoleDoor, after map[string]any, doneAction string,
) (string, error) {
	recorded, err := json.Marshal(after)
	if err != nil {
		return "", fmt.Errorf("encode the decision: %w", err)
	}
	id := door.ConsoleAuditEventID
	var audit struct {
		ActorType, ActorID, Action, TargetID string
		Same, Fresh, Used                    bool
	}
	err = tx.Raw(`
		SELECT audit.actor_type, audit.actor_id, audit.action, audit.target_id,
		       audit.after_state IS NOT DISTINCT FROM ?::jsonb,
		       audit.occurred_at BETWEEN clock_timestamp() - interval '5 minutes' AND clock_timestamp(),
		       EXISTS (SELECT 1 FROM audit_events AS used
		                WHERE used.action = ? AND used.metadata ->> 'console_audit_event_id' = audit.id::text)
		  FROM audit_events AS audit WHERE audit.id = ?`, string(recorded), doneAction, id).
		Row().Scan(&audit.ActorType, &audit.ActorID, &audit.Action, &audit.TargetID, &audit.Same, &audit.Fresh,
		&audit.Used)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "", fmt.Errorf("%w: console audit event %s does not exist", ErrInvalidConsoleDoor, id)
	case err != nil:
		return "", fmt.Errorf("read the console audit event: %w", err)
	case audit.ActorType != "admin_user" || audit.Action != consoleAction:
		return "", fmt.Errorf("%w: audit event %s is not this console decision", ErrInvalidConsoleDoor, id)
	case !strings.EqualFold(audit.TargetID, targetID) || !audit.Same:
		return "", fmt.Errorf("%w: console audit event %s records another decision", ErrInvalidConsoleDoor, id)
	case !audit.Fresh:
		return "", fmt.Errorf("%w: console audit event %s is not from the last few minutes", ErrInvalidConsoleDoor, id)
	case audit.Used:
		return "", fmt.Errorf("%w: console audit event %s was already used", ErrInvalidConsoleDoor, id)
	}
	return audit.ActorID, nil
}

// The change's own audit row, for a door whose change is written outside this package.
func RecordConsoleDoorAudit(
	tx *gorm.DB, door ConsoleDoor, person, action, targetType, targetID string, before, after map[string]any,
) (DoorAnswer, error) {
	return recordDoorAudit(tx, door, person, auditEntry{
		Action: action, TargetType: targetType, TargetID: targetID, Before: before, After: after,
	})
}

// The change's own audit row: the person as its actor, the key and the console's row in its metadata.
func recordDoorAudit(tx *gorm.DB, door ConsoleDoor, person string, entry auditEntry) (DoorAnswer, error) {
	entry.Operator = person
	if entry.Metadata == nil {
		entry.Metadata = map[string]any{}
	}
	entry.Metadata["reason"] = door.Reason
	entry.Metadata["console_audit_event_id"] = door.ConsoleAuditEventID.String()
	entry.Metadata["api_key"] = door.Operator
	id, err := recordAuditTx(tx, entry)
	if err != nil {
		return DoorAnswer{}, err
	}
	answer := DoorAnswer{AuditEventID: id, ConsoleAuditEventID: door.ConsoleAuditEventID, By: person}
	if err := tx.Raw(`SELECT occurred_at FROM audit_events WHERE id = ?`, id).Scan(&answer.At).Error; err != nil {
		return DoorAnswer{}, fmt.Errorf("read the audit event's time: %w", err)
	}
	answer.At = answer.At.UTC()
	return answer, nil
}
