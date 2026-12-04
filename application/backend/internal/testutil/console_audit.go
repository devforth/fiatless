package testutil

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The row a console door writes as fiatless_admin before it calls the backend, as owner@example.test; its id.
func ConsoleAuditEvent(t *testing.T, db *gorm.DB, action, targetType, targetID string, after map[string]any) uuid.UUID {
	t.Helper()
	recorded, err := json.Marshal(after)
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.New()
	WithPostgresRole(t, db, PostgresAdminRole, func(console *gorm.DB) {
		MustExec(t, console, `
			INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, after_state, occurred_at)
			VALUES (?, 'admin_user', 'owner@example.test', ?, ?, ?, ?::jsonb, clock_timestamp())`,
			id, action, targetType, targetID, string(recorded))
	})
	return id
}
