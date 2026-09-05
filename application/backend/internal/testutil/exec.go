package testutil

import (
	"strings"
	"testing"

	"gorm.io/gorm"
)

// MustExec runs one statement and fails the test, naming the statement's
// first word, when it is refused.
func MustExec(t *testing.T, db *gorm.DB, query string, args ...any) {
	t.Helper()
	if err := db.Exec(query, args...).Error; err != nil {
		t.Fatalf("exec %q: %v\nquery: %s", strings.Fields(query)[0], err, strings.TrimSpace(query))
	}
}

// WithTriggersDisabled runs fn in one transaction with every user trigger on
// table switched off, so a test can age a database-stamped time on a row a
// trigger has frozen instead of sleeping. Foreign keys and CHECKs stay
// enforced. Never call it while another session of the same test holds a lock
// on table: ALTER TABLE takes ACCESS EXCLUSIVE and would wait on it.
func WithTriggersDisabled(t *testing.T, db *gorm.DB, table string, fn func(tx *gorm.DB)) {
	t.Helper()
	if err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("ALTER TABLE " + table + " DISABLE TRIGGER USER").Error; err != nil {
			return err
		}
		fn(tx)
		return tx.Exec("ALTER TABLE " + table + " ENABLE TRIGGER USER").Error
	}); err != nil {
		t.Fatalf("mutate %s with triggers disabled: %v", table, err)
	}
}
