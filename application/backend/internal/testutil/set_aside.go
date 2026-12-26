package testutil

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// ConsoleSetAsideSQL is one SQL constant of the console's set-aside door, read from its source so a test runs
// what operators run, with gorm's placeholders.
func ConsoleSetAsideSQL(t *testing.T, name string) string {
	t.Helper()
	backend, err := backendDir()
	if err != nil {
		t.Fatal(err)
	}
	source, err := os.ReadFile(filepath.Join(backend, "..", "frontend", "admin-app", "src", "api", "quarantine.ts"))
	if err != nil {
		t.Fatalf("read the console's set-aside door: %v", err)
	}
	match := regexp.MustCompile("const " + name + " = `([^`]+)`").FindSubmatch(source)
	if match == nil {
		t.Fatalf("the console's set-aside door no longer declares %s", name)
	}
	return strings.ReplaceAll(string(match[1]), "$1", "?")
}

// ReturnSetAside presses the console's Retry door, as the console's role, on the case the item waits in.
func ReturnSetAside(t *testing.T, db *gorm.DB, item uuid.UUID) {
	t.Helper()
	var caseID uuid.UUID
	if err := db.Raw(`SELECT id FROM lane_item_quarantine WHERE item_id = ? AND quarantined_at IS NOT NULL`,
		item).Row().Scan(&caseID); err != nil {
		t.Fatalf("find the set-aside case of %s: %v", item, err)
	}
	door := ConsoleSetAsideSQL(t, "RETURN_SQL")
	WithPostgresRole(t, db, PostgresAdminRole, func(admin *gorm.DB) {
		returned := admin.Exec(door, caseID)
		if returned.Error != nil || returned.RowsAffected != 1 {
			t.Fatalf("the console returns %s: %d rows, %v", item, returned.RowsAffected, returned.Error)
		}
	})
}

// FailSetAsideClears makes the statement that ends an item's run fail as a serialization failure would, so the
// transaction of an item that just succeeded rolls back on a transient error.
func FailSetAsideClears(t *testing.T, db *gorm.DB) (lift func()) {
	t.Helper()
	MustExec(t, db, `CREATE OR REPLACE FUNCTION test_fail_set_aside_clear() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'could not serialize access' USING ERRCODE = '40001'; END $$`)
	MustExec(t, db, `CREATE TRIGGER test_fail_set_aside_clear BEFORE DELETE ON lane_item_quarantine
		FOR EACH STATEMENT EXECUTE FUNCTION test_fail_set_aside_clear()`)
	return func() { MustExec(t, db, `DROP TRIGGER test_fail_set_aside_clear ON lane_item_quarantine`) }
}

// SetAsideState reads an item's case as counting or operator_attention/failures/code, or "none".
func SetAsideState(t *testing.T, db *gorm.DB, lane string, item uuid.UUID) string {
	t.Helper()
	var state string
	if err := db.Raw(`
		SELECT COALESCE(max(CASE WHEN quarantined_at IS NULL THEN 'counting' ELSE 'operator_attention' END || '/' ||
		                    consecutive_failures || '/' || failure_code), 'none')
		  FROM lane_item_quarantine WHERE lane = ? AND item_id = ?`, lane, item).Scan(&state).Error; err != nil {
		t.Fatal(err)
	}
	return state
}

// CloseCase closes a payout's reconciliation case with its audit row, resolved or cancelled, and leaves the payout open,
// as the door older releases had did.
func CloseCase(t *testing.T, db *gorm.DB, caseID uuid.UUID, outcome string) {
	t.Helper()
	MustExec(t, db, `
		WITH audit AS (
		    INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at)
		    VALUES (gen_random_uuid(), 'admin_user', 'owner@example.test', 'outbound_reconciliation_case.' || ?::text,
		            'outbound_reconciliation_case', ?, '{}', clock_timestamp())
		    RETURNING id)
		UPDATE outbound_reconciliation_cases AS closed
		   SET status = ?, resolution_code = 'checked_by_hand', resolution_actor_id = 'owner@example.test',
		       resolution_audit_event_id = audit.id, resolved_at = clock_timestamp(), updated_at = clock_timestamp()
		  FROM audit WHERE closed.id = ?`, outcome, caseID.String(), outcome, caseID)
}
