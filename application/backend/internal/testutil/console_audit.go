package testutil

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A door's body as the console sends it: the audit row recording the body is written first and named in it. A body
// that is no JSON object, names a row already, or holds what the trail cannot (a NUL) goes as it is.
func ConsoleBoundBody(t *testing.T, db *gorm.DB, action, targetType, targetID, body string) string {
	t.Helper()
	var sent map[string]any
	if !strings.HasPrefix(body, "{") || strings.Contains(body, "console_audit_event_id") ||
		strings.Contains(body, `\u0000`) || json.Unmarshal([]byte(body), &sent) != nil {
		return body
	}
	member := `"console_audit_event_id":"` + ConsoleAuditEvent(t, db, action, targetType, targetID, sent).String() + `"`
	if len(sent) == 0 {
		return "{" + member + "}"
	}
	return strings.Replace(body, "{", "{"+member+",", 1)
}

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
