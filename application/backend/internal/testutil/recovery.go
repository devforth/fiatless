package testutil

import (
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// OpenRecoveryHold opens a point-in-time recovery as recovery-begin does; accept closes it as recovery-accept does.
func OpenRecoveryHold(t *testing.T, db *gorm.DB) (accept func()) {
	t.Helper()
	opened, hold := uuid.New(), uuid.New()
	MustExec(t, db, `
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at)
		VALUES (?, 'admin_user', 'cli:recovery-test', 'recovery.opened', 'recovery_hold', ?, '{}', now())`,
		opened, hold.String())
	MustExec(t, db, `
		INSERT INTO recovery_holds (id, cause, restored_through, opened_by, open_reason, open_audit_event_id)
		VALUES (?, 'declared', now(), 'cli:recovery-test', 'a test restore', ?)`, hold, opened)
	return func() {
		t.Helper()
		accepted := uuid.New()
		MustExec(t, db, `
			INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at)
			VALUES (?, 'admin_user', 'cli:recovery-test', 'recovery.accepted', 'recovery_hold', ?, '{}', now())`,
			accepted, hold.String())
		MustExec(t, db, `
			UPDATE recovery_holds SET accepted_by = 'cli:recovery-test', accept_reason = 'checked',
			       accept_audit_event_id = ?, accepted_at = clock_timestamp() WHERE id = ?`, accepted, hold)
	}
}
