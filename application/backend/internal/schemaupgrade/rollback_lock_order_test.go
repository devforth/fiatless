package schemaupgrade

import (
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

// `migrate down 1` runs only the head's down, so the head must carry the evidence fence itself.
func TestTheHeadRollbackRefusesToDestroyEvidenceOnItsOwn(t *testing.T) {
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
