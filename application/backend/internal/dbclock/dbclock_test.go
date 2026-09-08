package dbclock_test

import (
	"fmt"
	"os"
	"testing"
	"time"

	"gorm.io/gorm"

	"fiatless/internal/dbclock"
	"fiatless/internal/testutil"
)

func TestMain(m *testing.M) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		fmt.Fprintln(os.Stderr, "start shared postgres:", err)
		os.Exit(1)
	}
	code := m.Run()
	cleanup()
	os.Exit(code)
}

// The property the split protects: inside one transaction the transaction
// clock stands still while the wall clock moves.
func TestTransactionStandsWhileWallMoves(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	err := db.Transaction(func(tx *gorm.DB) error {
		txStart, err := dbclock.Transaction(tx)
		if err != nil {
			return err
		}
		wallBefore, err := dbclock.Wall(tx)
		if err != nil {
			return err
		}
		if err := tx.Exec("SELECT pg_sleep(0.05)").Error; err != nil {
			return err
		}
		txLater, err := dbclock.Transaction(tx)
		if err != nil {
			return err
		}
		wallAfter, err := dbclock.Wall(tx)
		if err != nil {
			return err
		}

		if !txLater.Equal(txStart) {
			t.Errorf("transaction time moved across pg_sleep: %s -> %s", txStart, txLater)
		}
		// pg_sleep and clock_timestamp() share the server's clock; the
		// millisecond of slack covers pg_sleep's float deadline rounding.
		if moved := wallAfter.Sub(wallBefore); moved < 49*time.Millisecond {
			t.Errorf("wall time moved %s across pg_sleep(0.05), want >= 50ms", moved)
		}
		if wallBefore.Before(txStart) {
			t.Errorf("wall time %s precedes the transaction start %s", wallBefore, txStart)
		}
		for name, value := range map[string]time.Time{
			"transaction": txStart, "wall": wallBefore,
		} {
			if value.IsZero() || value.Location() != time.UTC {
				t.Errorf("%s time %s: want a non-zero UTC value", name, value)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
