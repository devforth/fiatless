package schemaupgrade

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

// Tables a rollback must not lock before evm_sweep_sessions.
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

// A live queue writer reaches the execution tables through its insert trigger; a rollback that locks one
// before evm_sweep_sessions deadlocks with it instead of reaching the guard that refuses cleanly.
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

// `migrate down 1` runs only the head's down, so the head must carry the evidence fence itself.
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

func highestOnDiskMigrationVersion(t *testing.T, dir string) int {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read migrations dir %s: %v", dir, err)
	}
	highest := -1
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		prefix, _, ok := strings.Cut(entry.Name(), "_")
		if !ok {
			continue
		}
		if version, err := strconv.Atoi(prefix); err == nil && version > highest {
			highest = version
		}
	}
	if highest < 0 {
		t.Fatalf("no numbered migration files found in %s", dir)
	}
	return highest
}
