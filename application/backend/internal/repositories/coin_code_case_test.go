package repositories_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"fiatless/internal/testutil"

	"github.com/google/uuid"
)

// The API compares coin codes without regard to case, so the schema holds one coin per code in any case, and an
// upgrade over two that differ only by case stops naming them.
func TestTwoCoinCodesThatDifferOnlyByCaseCannotBothExist(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	insert := func(code string) error {
		return db.Exec(`INSERT INTO coins (id, code, name, symbol, is_active) VALUES (?, ?, 'Case', 'CASE', true)`,
			uuid.New(), code).Error
	}
	if err := insert("case-coin"); err != nil {
		t.Fatalf("seed the coin: %v", err)
	}
	if err := insert("CASE-coin"); err == nil || !strings.Contains(err.Error(), "uq_coins_lower_code") {
		t.Fatalf("a second coin differing only by case = %v, want uq_coins_lower_code to refuse it", err)
	}

	paths, err := filepath.Glob("../../migrations/*_a_coin_code_names_one_coin_in_any_case.up.sql")
	if err != nil || len(paths) != 1 {
		t.Fatalf("the migration = %v, %v; want one file", paths, err)
	}
	up, err := os.ReadFile(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	testutil.MustExec(t, db, `DROP INDEX uq_coins_lower_code`)
	if err := insert("CASE-coin"); err != nil {
		t.Fatalf("seed the clash the upgrade meets: %v", err)
	}
	// The upgrade's own refusal, alone: a multi-statement file reports its failure on the next statement.
	start, end := strings.Index(string(up), "DO $refuse$"), strings.Index(string(up), "$refuse$;")
	if start < 0 || end < start {
		t.Fatal("the upgrade carries no refusal of codes that differ only by case")
	}
	refused := db.Exec(string(up)[start : end+len("$refuse$;")]).Error
	if refused == nil || !strings.Contains(refused.Error(), "coin codes CASE-coin, case-coin differ only by case") {
		t.Fatalf("the upgrade over a clash = %v, want it refused naming both codes", refused)
	}
	testutil.MustExec(t, db, `DELETE FROM coins WHERE code = 'CASE-coin'`)
	testutil.MustExec(t, db, string(up))
	if err := insert("CASE-coin"); err == nil {
		t.Fatal("the upgrade applied on a clean table creates no index")
	}
}
