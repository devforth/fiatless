package ops

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// auditEntry is one operator action, as recorded in audit_events.
//
// Every action in this package writes one. The table has existed since
// migration 7 and had no writer at all, which meant an operator could change
// the deployment's behaviour and leave nothing behind saying so.
type auditEntry struct {
	Operator string
	Action   string
	// ProjectID scopes the row to one tenant. Most operator actions are
	// deployment-wide and leave it nil; a few must set it, because the row is
	// referenced by a table that checks the tenant matches — resolving an
	// outbound reconciliation case is refused outright when it does not.
	ProjectID  *uuid.UUID
	TargetType string
	TargetID   string
	Before     map[string]any
	After      map[string]any
	Metadata   map[string]any
}

func recordAudit(ctx context.Context, db *gorm.DB, entry auditEntry) error {
	_, err := recordAuditTx(db.WithContext(ctx), entry)
	return err
}

func recordAuditTx(tx *gorm.DB, entry auditEntry) (uuid.UUID, error) {
	before, err := encodeAuditState(entry.Before)
	if err != nil {
		return uuid.Nil, err
	}
	after, err := encodeAuditState(entry.After)
	if err != nil {
		return uuid.Nil, err
	}
	metadata := entry.Metadata
	if metadata == nil {
		metadata = map[string]any{}
	}
	encodedMetadata, err := json.Marshal(metadata)
	if err != nil {
		return uuid.Nil, fmt.Errorf("encode audit metadata: %w", err)
	}

	id := uuid.New()
	// occurred_at comes from the database, never from this process: the row is
	// compared against other database timestamps, and an app clock that drifts
	// would reorder the audit trail.
	result := tx.Exec(`
		INSERT INTO audit_events (
			id, project_id, actor_type, actor_id, action, target_type, target_id,
			before_state, after_state, metadata, occurred_at
		) VALUES (?, ?, 'admin_user', ?, ?, ?, ?, ?::jsonb, ?::jsonb, ?::jsonb, clock_timestamp())
	`, id, entry.ProjectID, entry.Operator, entry.Action, entry.TargetType, entry.TargetID,
		before, after, string(encodedMetadata))
	if result.Error != nil {
		return uuid.Nil, fmt.Errorf("record audit event: %w", result.Error)
	}
	return id, nil
}

func encodeAuditState(state map[string]any) (any, error) {
	if state == nil {
		return nil, nil
	}
	encoded, err := json.Marshal(state)
	if err != nil {
		return nil, fmt.Errorf("encode audit state: %w", err)
	}
	return string(encoded), nil
}
