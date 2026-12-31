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
// the triggers that keep the custody totals, which no guard depends on.
// ALTER TABLE takes ACCESS EXCLUSIVE: never call it while another session holds a lock on table.
func WithTriggersDisabled(t *testing.T, db *gorm.DB, table string, fn func(tx *gorm.DB)) {
	t.Helper()
	if err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("ALTER TABLE " + table + " DISABLE TRIGGER USER").Error; err != nil {
			return err
		}
		if err := EnableTotalsTriggers(tx, table); err != nil {
			return err
		}
		fn(tx)
		return tx.Exec("ALTER TABLE " + table + " ENABLE TRIGGER USER").Error
	}); err != nil {
		t.Fatalf("mutate %s with triggers disabled: %v", table, err)
	}
}

// PastThePayoutEndingRules writes what the schema refuses: a payout ended, and its holds freed, while its bytes may
// land. Every other rule and event of the statements stands.
func PastThePayoutEndingRules(t *testing.T, db *gorm.DB, fn func(tx *gorm.DB)) {
	t.Helper()
	if err := db.Transaction(func(tx *gorm.DB) error {
		switched := func(how string) {
			MustExec(t, tx, "ALTER TABLE withdrawals "+how+" TRIGGER withdrawals_confirmation_guard")
			MustExec(t, tx, "ALTER TABLE withdrawal_reservations "+how+" TRIGGER withdrawal_reservations_identity_guard")
		}
		switched("DISABLE")
		fn(tx)
		MustExec(t, tx, "SET CONSTRAINTS ALL IMMEDIATE")
		switched("ENABLE")
		return nil
	}); err != nil {
		t.Fatalf("write past the payout ending rules: %v", err)
	}
}
