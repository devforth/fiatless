package schemarules

import (
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"gorm.io/gorm"
)

// 208 is the v1 baseline; later downs are included, as a real rollback runs through them first.
func baselineTeardownBody(t *testing.T) string {
	t.Helper()
	return testutil.ConcatenatedDownMigrationsFrom(t, 208)
}

// Proves only the refusal: it would also pass against a guard that refuses an empty database.
func TestTheBaselineTeardownRefusesToDestroyMoneyEvidence(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)
	payout := testutil.CreateOutboundWithdrawal(t, db, fixture, fixture.NativeAssetID, "1")

	err := db.Transaction(func(tx *gorm.DB) error {
		return tx.Exec(baselineTeardownBody(t)).Error
	})
	if err == nil {
		t.Fatal("the teardown destroyed a database holding a queued payout")
	}
	if testutil.PostgresCode(err) != "55000" ||
		!strings.Contains(err.Error(), "refusing to roll back the v1 baseline") {
		t.Fatalf("teardown error = %v, want the 55000 evidence refusal", err)
	}

	var surviving int64
	if err := db.Raw("SELECT count(*) FROM withdrawals WHERE id = ?", payout.ID).Scan(&surviving).Error; err != nil {
		t.Fatal(err)
	}
	if surviving != 1 {
		t.Fatalf("queued payout rows after the refusal = %d, want 1", surviving)
	}
}
