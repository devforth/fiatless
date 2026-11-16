package testutil

import (
	"strings"
	"testing"

	"gorm.io/gorm"
)

func MustExec(t *testing.T, db *gorm.DB, query string, args ...any) {
	t.Helper()
	if err := db.Exec(query, args...).Error; err != nil {
		t.Fatalf("exec %q: %v\nquery: %s", strings.Fields(query)[0], err, strings.TrimSpace(query))
	}
}

// Disables user triggers on table for fn, so a test can age a trigger-frozen time; FKs and CHECKs stay on, and so do
// the triggers that keep migration 138's totals, which no guard depends on.
// ALTER TABLE takes ACCESS EXCLUSIVE: never call it while another session holds a lock on table.
func WithTriggersDisabled(t *testing.T, db *gorm.DB, table string, fn func(tx *gorm.DB)) {
	t.Helper()
	if err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("ALTER TABLE " + table + " DISABLE TRIGGER USER").Error; err != nil {
			return err
		}
		if err := enableTotalsTriggers(tx, table); err != nil {
			return err
		}
		fn(tx)
		return tx.Exec("ALTER TABLE " + table + " ENABLE TRIGGER USER").Error
	}); err != nil {
		t.Fatalf("mutate %s with triggers disabled: %v", table, err)
	}
}
