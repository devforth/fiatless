package testutil

import (
	"strings"
	"testing"

	"gorm.io/gorm"
)

// MustExec runs one statement and fails the test with the statement's first
// word when it is refused. Seeding code calls it dozens of times per fixture,
// so the failure names the statement rather than a line number.
func MustExec(t *testing.T, db *gorm.DB, query string, args ...any) {
	t.Helper()
	if err := db.Exec(query, args...).Error; err != nil {
		t.Fatalf("exec %q: %v\nquery: %s", strings.Fields(query)[0], err, strings.TrimSpace(query))
	}
}

// WithTriggersDisabled runs fn inside one transaction with every user trigger
// on table switched off, then switches them back on before committing.
//
// It exists for one purpose: moving a database-stamped time on a row a
// migration-8 trigger has frozen (plans, observations, signed intents), so a
// test can age evidence instead of sleeping until the database clock passes
// it. Tests own their database (NewPostgresDB clones one per test) and connect
// as the schema owner, which is what ALTER TABLE ... DISABLE TRIGGER needs.
// Foreign keys are internal triggers and stay enforced; CHECK constraints are
// not triggers and stay enforced.
//
// Never call it while another session of the same test holds a lock on
// table: ALTER TABLE takes ACCESS EXCLUSIVE and would wait on that session.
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
