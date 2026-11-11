package schemaupgrade

import (
	"errors"
	"strconv"
	"strings"
	"testing"

	"fiatless/internal/testutil"

	"gorm.io/gorm"
)

// prove-reversible cannot see this: its up-one re-applies the key before the dump.
func TestTheLateWorkKeyRollbackRestoresTheNetworkInTheKey(t *testing.T) {
	t.Cleanup(startPostgres(t))
	up := migrationBySlug(t, "_the_late_work_queue_checks_its_transaction_by_key", "up")
	version, err := strconv.ParseUint(up[:strings.Index(up, "_")], 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	db := testutil.NewPostgresDB(t)
	key := func(tx *gorm.DB) string {
		t.Helper()
		var definition string
		if err := tx.Raw(`SELECT pg_get_constraintdef(oid) FROM pg_constraint
			WHERE conrelid = 'public.late_work_transactions'::regclass
			  AND conname = 'fk_late_work_transactions_transaction'`).Row().Scan(&definition); err != nil {
			t.Fatalf("read the queue's key: %v", err)
		}
		return definition
	}
	if got, want := key(db), "FOREIGN KEY (chain_transaction_id) REFERENCES chain_transactions(id) ON DELETE CASCADE"; got != want {
		t.Fatalf("the queue's key = %s, want %s", got, want)
	}
	rolledBack := errors.New("rolled back")
	err = db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(testutil.ConcatenatedDownMigrationsFrom(t, version)).Error; err != nil {
			return err
		}
		// Migration 120's key.
		want := "FOREIGN KEY (chain_transaction_id, blockchain_id) REFERENCES chain_transactions(id, blockchain_id) " +
			"ON DELETE CASCADE"
		if got := key(tx); got != want {
			t.Errorf("the rollback restores the queue's key as %s, want %s", got, want)
		}
		return rolledBack
	})
	if !errors.Is(err, rolledBack) {
		t.Fatalf("the rollback of migration %d: %v", version, err)
	}
}
