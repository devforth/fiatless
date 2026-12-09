package repositories_test

import (
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
)

// The API compares coin codes without regard to case, so the schema holds one coin per code in any case.
func TestTwoCoinCodesThatDifferOnlyByCaseCannotBothExist(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	insert := func(code string) error {
		return db.Exec(`INSERT INTO coins (id, code, name, symbol) VALUES (?, ?, 'Case', 'CASE')`,
			uuid.New(), code).Error
	}
	if err := insert("case-coin"); err != nil {
		t.Fatalf("seed the coin: %v", err)
	}
	if err := insert("CASE-coin"); err == nil || !strings.Contains(err.Error(), "uq_coins_lower_code") {
		t.Fatalf("a second coin differing only by case = %v, want uq_coins_lower_code to refuse it", err)
	}
}
