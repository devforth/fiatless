package repositories_test

import (
	"testing"

	"fiatless/internal/testutil"

	"gorm.io/gorm"
)

// TestTheCanonicalCheckpointSpendGateIsInstalled replaces the migration-15
// down-guard/round-trip test.
//
// That test rolled version 15 back to exercise its "cannot remove canonical EVM spend
// gate while outbound capability or nonterminal work exists" refusal, then re-applied
// it. The refusal is now the baseline's single evidence guard, and the version
// boundary it rolled across is gone.
//
// What survives is the destination, and it is worth stating on its own: the guard
// that stops a withdrawal reservation being spent against a checkpoint the chain has
// not confirmed is PRESENT. Its absence would not fail any lane loudly — reservations
// would simply start succeeding against unconfirmed state.
func TestTheCanonicalCheckpointSpendGateIsInstalled(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	assertCanonicalCheckpointReservationTrigger(t, db, true)
}

func assertCanonicalCheckpointReservationTrigger(t *testing.T, db *gorm.DB, want bool) {
	t.Helper()
	var exists bool
	if err := db.Raw(`
		SELECT EXISTS (
			SELECT 1 FROM pg_trigger
			 WHERE tgname = 'withdrawal_reservations_canonical_checkpoint_guard'
			   AND NOT tgisinternal
		)
	`).Scan(&exists).Error; err != nil {
		t.Fatal(err)
	}
	if exists != want {
		t.Fatalf("canonical checkpoint reservation trigger exists = %t, want %t", exists, want)
	}
}
