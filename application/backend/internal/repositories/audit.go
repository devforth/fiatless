package repositories

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/reqctx"
)

// One audit row, written in the change's own transaction; it answers the row's id and time.
func RecordAudit(
	tx *gorm.DB, actorType models.AuditActorType, actor, action, targetType, targetID string,
	before, after, metadata map[string]any,
) (uuid.UUID, time.Time, error) {
	if metadata == nil {
		metadata = map[string]any{}
	}
	var states [3]any
	for index, state := range [3]map[string]any{before, after, metadata} {
		if state == nil {
			continue
		}
		encoded, err := json.Marshal(state)
		if err != nil {
			return uuid.Nil, time.Time{}, fmt.Errorf("encode the audit row of %s: %w", action, err)
		}
		states[index] = string(encoded)
	}
	id := uuid.New()
	requestID, sourceIP, userAgent := reqctx.AuditSource(tx.Statement.Context)
	// Database clock: a drifting app clock would reorder the audit trail.
	var at time.Time
	if err := tx.Raw(`
		INSERT INTO audit_events (
			id, actor_type, actor_id, action, target_type, target_id,
			before_state, after_state, metadata, request_id, source_ip, user_agent, occurred_at
		) VALUES (?, ?, ?, ?, ?, ?, ?::jsonb, ?::jsonb, ?::jsonb, ?, ?::inet, ?, clock_timestamp())
		RETURNING occurred_at
	`, id, actorType, actor, action, targetType, targetID, states[0], states[1], states[2], requestID, sourceIP,
		userAgent).Scan(&at).Error; err != nil {
		return uuid.Nil, time.Time{}, fmt.Errorf("record the audit row of %s: %w", action, err)
	}
	return id, at.UTC(), nil
}
