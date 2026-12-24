package repositories_test

import (
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/repositories/repositoriestest"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

func TestExternalAPIAcceptedAssetWithoutAccountIsNotSpendable(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedExternalAssetFixture(t, db, "ethereum", new(18), ledger.AmountModelAtomicInteger)
	store := repositoriestest.NewExternalStore(t, db, fixture.NetworkID)
	testutil.SeedDepositWallet(t, db, fixture.NetworkID, "balance")

	balances, err := store.GetLedgerBalances(t.Context(), fixture.NetworkID)
	if err != nil {
		t.Fatal(err)
	}
	if len(balances) != 1 || balances[0].ChainAssetID != fixture.AssetID ||
		balances[0].Confirmed.String() != "0" || balances[0].Held.String() != "0" ||
		balances[0].Available.String() != "0" || balances[0].Spendable {
		t.Fatalf("balance of an accepted asset without an account = %#v", balances)
	}
}
