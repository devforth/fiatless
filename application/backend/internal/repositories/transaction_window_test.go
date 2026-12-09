package repositories_test

import (
	"context"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/repositories/repositoriestest"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// created_to is exclusive, as the contract says: a transaction at the boundary is in the window it opens, not the one
// it closes, so adjacent windows never both list it.
func TestABoundaryTransactionIsInExactlyOneOfTwoAdjacentWindows(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)
	store := repositoriestest.NewExternalStore(t, db, fixture.BlockchainID)
	policyID, version := seedAmountsConfirmationPolicy(t, db, fixture.BlockchainID)
	transactionID := seedAmountsTransaction(t, db, fixture.BlockchainID, policyID, version, "0xboundary")
	seedTransactionRole(t, db, fixture.BlockchainID, transactionID, "deposit")
	var boundary time.Time
	if err := db.Raw(`SELECT created_at FROM chain_transactions WHERE id = ?`, transactionID).
		Scan(&boundary).Error; err != nil {
		t.Fatal(err)
	}
	boundary = boundary.UTC()
	window := func(from, to time.Time) int {
		records, err := store.ListTransactions(context.Background(), repositories.TransactionListQuery{
			Limit: 10, CreatedFrom: &from, CreatedTo: &to,
		})
		if err != nil {
			t.Fatal(err)
		}
		return len(records)
	}
	if before, after := window(boundary.Add(-time.Hour), boundary), window(boundary, boundary.Add(time.Hour)); before != 0 ||
		after != 1 {
		t.Fatalf("the window ending at the transaction lists it %d times and the one starting there %d, want 0 and 1",
			before, after)
	}
}
