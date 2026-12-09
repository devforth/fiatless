package ops

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/reqctx"
)

type auditEntry struct {
	// admin_user when empty; the api's own startup records as system.
	ActorType  string
	Operator   string
	Action     string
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

	actorType := entry.ActorType
	if actorType == "" {
		actorType = "admin_user"
	}
	id := uuid.New()
	requestID, sourceIP, userAgent := reqctx.AuditSource(tx.Statement.Context)
	// Database clock: a drifting app clock would reorder the audit trail.
	result := tx.Exec(`
		INSERT INTO audit_events (
			id, actor_type, actor_id, action, target_type, target_id,
			before_state, after_state, metadata, request_id, source_ip, user_agent, occurred_at
		) VALUES (?, ?, ?, ?, ?, ?, ?::jsonb, ?::jsonb, ?::jsonb, ?, ?::inet, ?, clock_timestamp())
	`, id, actorType, entry.Operator, entry.Action, entry.TargetType, entry.TargetID,
		before, after, string(encodedMetadata), requestID, sourceIP, userAgent)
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
