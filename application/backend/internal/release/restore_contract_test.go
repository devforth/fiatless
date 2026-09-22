package release

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/testutil"
)

// The test must read the file operators run, never a copy.
const restoreContractPath = "../../../deploy/restore/restore-contract.sql"

func TestMain(m *testing.M) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		fmt.Fprintf(os.Stderr, "start shared postgres: %v\n", err)
		os.Exit(1)
	}
	code := m.Run()
	cleanup()
	os.Exit(code)
}

func TestRestoreEvidenceIsStableAndNonVacuous(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	installSchemaMigrations(t, db)

	baseline := captureRestoreEvidence(t, db)
	seedCoin(t, db, "restore-contract-fixture")

	first := captureRestoreEvidence(t, db)
	second := captureRestoreEvidence(t, db)

	if strings.Join(first, "\n") != strings.Join(second, "\n") {
		t.Fatalf("restore evidence is not reproducible on an unchanged database\nfirst:\n%s\nsecond:\n%s",
			strings.Join(first, "\n"), strings.Join(second, "\n"))
	}

	coins := evidenceLine(t, first, "table coins ")
	if coins == evidenceLine(t, baseline, "table coins ") {
		t.Fatalf("evidence did not move when a row was added, so it cannot see one going missing either: %q", coins)
	}
	if strings.Contains(coins, "digest=empty") {
		t.Fatalf("evidence reports no content digest for a non-empty table: %q", coins)
	}

	wantVersion := highestMigrationVersion(t)
	schemaLine := evidenceLine(t, first, "schema_version ")
	if schemaLine != fmt.Sprintf("schema_version %d dirty=false", wantVersion) {
		t.Fatalf("evidence reports %q, but the shipped migration set ends at version %d; a database restored "+
			"behind the deployed images must be visible here", schemaLine, wantVersion)
	}
}

func TestRestoreEvidenceDetectsALostRow(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	installSchemaMigrations(t, db)
	seedCoin(t, db, "restore-contract-fixture")
	seedCoin(t, db, "restore-contract-survivor")

	before := captureRestoreEvidence(t, db)

	if err := db.Exec(`DELETE FROM public.coins WHERE code = 'restore-contract-fixture'`).Error; err != nil {
		t.Fatalf("simulate a lossy restore: %v", err)
	}
	after := captureRestoreEvidence(t, db)

	beforeCoins := evidenceLine(t, before, "table coins ")
	afterCoins := evidenceLine(t, after, "table coins ")
	if beforeCoins == afterCoins {
		t.Fatalf("evidence did not change when a committed row disappeared: %q", afterCoins)
	}
	if got, want := reportedRows(t, afterCoins), reportedRows(t, beforeCoins)-1; got != want {
		t.Fatalf("expected exactly one lost row to be reported (%d), got %d: %q", want, got, afterCoins)
	}

	for i := range before {
		if strings.HasPrefix(before[i], "table coins ") {
			continue
		}
		if before[i] != after[i] {
			t.Fatalf("unrelated evidence line changed:\n  before: %q\n  after:  %q", before[i], after[i])
		}
	}
}

func TestRestoreEvidenceDetectsAnEditedRow(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	installSchemaMigrations(t, db)
	seedCoin(t, db, "restore-contract-fixture")

	before := captureRestoreEvidence(t, db)

	if err := db.Exec(
		`UPDATE public.coins SET name = 'silently different' WHERE code = 'restore-contract-fixture'`,
	).Error; err != nil {
		t.Fatalf("simulate a mid-write restore: %v", err)
	}
	after := captureRestoreEvidence(t, db)

	beforeCoins := evidenceLine(t, before, "table coins ")
	afterCoins := evidenceLine(t, after, "table coins ")
	if reportedRows(t, beforeCoins) != reportedRows(t, afterCoins) {
		t.Fatalf("the fixture changed the row count, so this test would pass on a count-only digest: %q -> %q",
			beforeCoins, afterCoins)
	}
	if beforeCoins == afterCoins {
		t.Fatalf("evidence did not change when committed content was altered under an unchanged row count: %q", afterCoins)
	}
}

// A lost table does not fail the query; it must show in the relation inventory.
func TestRestoreEvidenceDetectsAMissingTable(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	installSchemaMigrations(t, db)
	before := captureRestoreEvidence(t, db)

	if err := db.Exec(`DROP TABLE public.audit_events CASCADE`).Error; err != nil {
		t.Fatalf("simulate a partially restored database: %v", err)
	}
	after := captureRestoreEvidence(t, db)

	relationsBefore := lineWithPrefix(t, before, "relations ")
	relationsAfter := lineWithPrefix(t, after, "relations ")
	if relationsBefore == relationsAfter {
		t.Fatal("the relation inventory did not move when a money-state table was lost; " +
			"a partial restore would diff clean")
	}
	for _, line := range after {
		if strings.HasPrefix(line, "table audit_events ") {
			t.Fatal("a dropped table is still reported as covered")
		}
	}
}

func lineWithPrefix(t *testing.T, lines []string, prefix string) string {
	t.Helper()
	for _, line := range lines {
		if strings.HasPrefix(line, prefix) {
			return line
		}
	}
	t.Fatalf("no %q line in the restore evidence", prefix)
	return ""
}

func captureRestoreEvidence(t *testing.T, db *gorm.DB) []string {
	t.Helper()

	lines, err := runRestoreEvidence(t, db)
	if err != nil {
		t.Fatalf("capture restore evidence: %v", err)
	}
	return lines
}

// One pinned connection: on a pool, the SETs and the SELECT can land on different backends.
func runRestoreEvidence(t *testing.T, db *gorm.DB) ([]string, error) {
	t.Helper()

	body, err := os.ReadFile(restoreContractPath)
	if err != nil {
		t.Fatalf("read %s: %v", restoreContractPath, err)
	}

	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("database handle: %v", err)
	}
	ctx := context.Background()
	conn, err := sqlDB.Conn(ctx)
	if err != nil {
		t.Fatalf("pin connection: %v", err)
	}
	defer func() { _ = conn.Close() }()

	// Must match the operators' PGOPTIONS: row rendering depends on them.
	for _, setting := range []string{"DateStyle = 'ISO, YMD'", "TimeZone = 'UTC'", "bytea_output = 'hex'"} {
		if _, err := conn.ExecContext(ctx, "SET "+setting); err != nil {
			t.Fatalf("pin session setting %q: %v", setting, err)
		}
	}

	rows, err := conn.QueryContext(ctx, string(body))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var lines []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			return nil, err
		}
		lines = append(lines, line)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(lines) == 0 {
		return nil, sql.ErrNoRows
	}
	return lines, nil
}

func reportedRows(t *testing.T, line string) int {
	t.Helper()

	_, rest, ok := strings.Cut(line, " rows=")
	if !ok {
		t.Fatalf("evidence line has no row count: %q", line)
	}
	count, _, ok := strings.Cut(rest, " ")
	if !ok {
		t.Fatalf("evidence line has no digest after its row count: %q", line)
	}
	value, err := strconv.Atoi(count)
	if err != nil {
		t.Fatalf("evidence line row count %q is not a number: %q", count, line)
	}
	return value
}

func evidenceLine(t *testing.T, lines []string, prefix string) string {
	t.Helper()

	for _, line := range lines {
		if strings.HasPrefix(line, prefix) {
			return line
		}
	}
	t.Fatalf("restore evidence has no %q line:\n%s", prefix, strings.Join(lines, "\n"))
	return ""
}

// The harness skips `migrate up`, so recreate the schema_migrations row it would leave.
func installSchemaMigrations(t *testing.T, db *gorm.DB) {
	t.Helper()

	if err := db.Exec(`CREATE TABLE IF NOT EXISTS public.schema_migrations (
	version BIGINT NOT NULL PRIMARY KEY,
	dirty BOOLEAN NOT NULL
)`).Error; err != nil {
		t.Fatalf("create schema_migrations: %v", err)
	}
	if err := db.Exec(
		`INSERT INTO public.schema_migrations (version, dirty) VALUES (?, false)`,
		highestMigrationVersion(t),
	).Error; err != nil {
		t.Fatalf("record applied migration version: %v", err)
	}
}

func seedCoin(t *testing.T, db *gorm.DB, code string) {
	t.Helper()

	if err := db.Exec(
		`INSERT INTO public.coins (id, code, name, symbol) VALUES (?, ?, ?, ?)`,
		uuid.NewString(), code, "Restore contract "+code, "RC",
	).Error; err != nil {
		t.Fatalf("seed coin %s: %v", code, err)
	}
}

func highestMigrationVersion(t *testing.T) uint64 {
	t.Helper()

	entries, err := os.ReadDir(testutil.MigrationsDir(t))
	if err != nil {
		t.Fatalf("read migrations dir: %v", err)
	}
	var highest uint64
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".up.sql") {
			continue
		}
		prefix, _, ok := strings.Cut(filepath.Base(name), "_")
		if !ok {
			continue
		}
		version, err := strconv.ParseUint(prefix, 10, 64)
		if err != nil {
			continue
		}
		if version > highest {
			highest = version
		}
	}
	if highest == 0 {
		t.Fatal("no numbered migrations found")
	}
	return highest
}

func TestEveryTableIsCoveredOrNamedAsExcluded(t *testing.T) {
	// Tables that legitimately differ across a restore; each needs a reason.
	excluded := map[string]string{
		"schema_migrations": "reported separately as the schema version line",
	}

	db := testutil.NewPostgresDB(t)
	installSchemaMigrations(t, db)

	var tables []string
	if err := db.Raw(`
		SELECT c.relname
		  FROM pg_class AS c
		  JOIN pg_namespace AS n ON n.oid = c.relnamespace
		 WHERE n.nspname = 'public' AND c.relkind = 'r'
		 ORDER BY c.relname
	`).Scan(&tables).Error; err != nil {
		t.Fatal(err)
	}
	if len(tables) < 50 {
		t.Fatalf("only %d tables found; this test would pass too easily", len(tables))
	}

	evidence := captureRestoreEvidence(t, db)
	covered := make(map[string]struct{}, len(evidence))
	for _, line := range evidence {
		if !strings.HasPrefix(line, "table ") {
			continue
		}
		covered[strings.Fields(line)[1]] = struct{}{}
	}

	var uncovered []string
	for _, table := range tables {
		if _, ok := excluded[table]; ok {
			continue
		}
		if _, ok := covered[table]; !ok {
			uncovered = append(uncovered, table)
		}
	}
	if len(uncovered) > 0 {
		t.Fatalf("the restore evidence claims every money-state table but does not "+
			"digest %d of them: %s", len(uncovered), strings.Join(uncovered, ", "))
	}
}
