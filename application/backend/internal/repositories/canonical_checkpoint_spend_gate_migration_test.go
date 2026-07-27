package repositories_test

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"gorm.io/gorm"
)

func TestCanonicalCheckpointSpendGateDownRequiresDisabledDrainedEVM(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	down := canonicalCheckpointSpendGateBody(t, "down")

	err := db.Transaction(func(tx *gorm.DB) error { return tx.Exec(down).Error })
	if err == nil || !strings.Contains(err.Error(), "cannot remove canonical EVM spend gate") {
		t.Fatalf("enabled EVM migration 15 down error = %v", err)
	}
	assertCanonicalCheckpointReservationTrigger(t, db, true)

	result := db.Model(&models.ChainAssetState{}).
		Where("blockchain_id = ?", fixture.BlockchainID).
		Update("withdraw_enabled", false)
	if result.Error != nil || result.RowsAffected != 2 {
		t.Fatalf("disable EVM withdrawal capabilities: rows=%d err=%v", result.RowsAffected, result.Error)
	}
	if err := db.Transaction(func(tx *gorm.DB) error { return tx.Exec(down).Error }); err != nil {
		t.Fatalf("disabled and drained migration 15 down: %v", err)
	}
	assertCanonicalCheckpointReservationTrigger(t, db, false)
	// Only migration 15's down was applied above (to exercise its guard), so
	// only migration 15's up is reapplied here. Reapplying the whole 15→head
	// range would recreate migration 16's still-present column and fail.
	if err := db.Exec(canonicalCheckpointSpendGateBody(t, "up")).Error; err != nil {
		t.Fatalf("reapply canonical checkpoint spend gate: %v", err)
	}
	assertCanonicalCheckpointReservationTrigger(t, db, true)
}

func canonicalCheckpointSpendGateBody(t *testing.T, direction string) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve migration test path")
	}
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(file), "..", "..", "migrations", "15_canonical_checkpoint_spend_gate."+direction+".sql"))
	if err != nil {
		t.Fatal(err)
	}
	body := strings.TrimSpace(string(raw))
	body = strings.TrimSpace(strings.TrimPrefix(body, "BEGIN;"))
	body = strings.TrimSpace(strings.TrimSuffix(body, "COMMIT;"))
	return body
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
