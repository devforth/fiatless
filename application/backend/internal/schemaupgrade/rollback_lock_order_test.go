package schemaupgrade

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

// sweepRelations are the tables a rollback must not reach for before it holds
// the session table.
var sweepRelations = []string{
	"evm_sweep_items",
	"evm_sweep_fee_reservations",
	"evm_sweep_leg_executions",
	"evm_sweep_signed_transaction_intents",
	"evm_sweep_native_plans",
	"evm_sweep_erc20_plans",
	"evm_sweep_erc20_plan_legs",
	"evm_sweep_balance_observations",
	"evm_sweep_erc20_balance_observations",
	"evm_sweep_nonce_allocations",
	"evm_sweep_transaction_links",
	"evm_sweep_fee_settlements",
}

// TestEveryRollbackTakesTheSessionLockFirst.
//
// A live queue writer holds chain policy in RowShare and then reaches into the
// execution tables through its insert trigger. A rollback that takes an
// execution table BEFORE evm_sweep_sessions closes that cycle, and Postgres
// resolves it by killing the rollback with a deadlock instead of letting it
// reach the capability guard that should have refused it cleanly.
//
// That is not hypothetical: a migration landed in this run doing exactly it,
// and because a rollback runs newest-first, the newest such migration decides
// whether the whole rollback deadlocks. Migrations 71 and 72 document the rule
// in prose; this is the enforcement, so migration 89 cannot reintroduce it.
func TestEveryRollbackTakesTheSessionLockFirst(t *testing.T) {
	dir := testutil.MigrationsDir(t)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	lockStatement := regexp.MustCompile(`(?is)LOCK\s+TABLE\s+(.*?);`)

	checked := 0
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".down.sql") {
			continue
		}
		body, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		locks := lockStatement.FindAllStringSubmatch(string(body), -1)
		if len(locks) == 0 {
			continue
		}
		// The relations this file locks, in the order it locks them.
		var order []string
		for _, lock := range locks {
			for _, relation := range strings.Split(lock[1], ",") {
				order = append(order, strings.TrimSpace(
					strings.TrimPrefix(strings.Fields(relation)[0], "public.")))
			}
		}

		sessionAt, firstSweepAt, firstSweep := -1, -1, ""
		for index, relation := range order {
			if relation == "evm_sweep_sessions" && sessionAt < 0 {
				sessionAt = index
			}
			for _, sweep := range sweepRelations {
				if relation == sweep && firstSweepAt < 0 {
					firstSweepAt, firstSweep = index, relation
				}
			}
		}
		if firstSweepAt < 0 {
			continue
		}
		checked++
		if sessionAt < 0 || sessionAt > firstSweepAt {
			t.Errorf("%s locks %s before evm_sweep_sessions; a rollback that reaches "+
				"an execution table first deadlocks against a live queue writer instead "+
				"of refusing cleanly. Put public.evm_sweep_sessions at the head of that "+
				"LOCK TABLE.", entry.Name(), firstSweep)
		}
	}
	if checked == 0 {
		t.Fatal("no down migration locks a sweep relation; this test would pass vacuously")
	}
}

// TestTheHeadRollbackRefusesToDestroyEvidenceOnItsOwn.
//
// TestTheBaselineTeardownRefusesToDestroyMoneyEvidence runs every down from the
// baseline head upward in ONE transaction, so any single copy of the emptiness
// guard satisfies it: a new head that forgot to carry the fence forward would
// still be caught by the copy below it and the suite would stay green. But
// `migrate down 1` runs the head's file and stops, and that is the command an
// operator reaches for.
//
// This runs the head's down alone. It is written against whichever version is
// highest on disk, so it moves with the head instead of pinning a number that
// goes stale the next time a migration lands.
func TestTheHeadRollbackRefusesToDestroyEvidenceOnItsOwn(t *testing.T) {
	t.Cleanup(startPostgres(t))
	dir := testutil.MigrationsDir(t)
	head := highestOnDiskMigrationVersion(t, dir)
	db := testutil.NewPostgresDB(t)
	if err := db.Exec(
		`INSERT INTO coins (id, code, name, symbol) VALUES (?, 'fence', 'Fence', 'FNC')`,
		uuid.New()).Error; err != nil {
		t.Fatal(err)
	}
	err := db.Transaction(func(tx *gorm.DB) error {
		return tx.Exec(testutil.ConcatenatedDownMigrationsFrom(t, uint64(head))).Error
	})
	if err == nil {
		t.Fatalf("the down of migration %d cleared a database that still holds rows", head)
	}
	var databaseError *pgconn.PgError
	if !errors.As(err, &databaseError) || databaseError.Code != "55000" ||
		!strings.Contains(databaseError.Message, "refusing to roll back the v1 baseline") {
		t.Fatalf("migration %d rollback error = %v, want the 55000 evidence refusal", head, err)
	}
}
