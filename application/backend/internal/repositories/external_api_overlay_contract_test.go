package repositories_test

import (
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/repositories/repositoriestest"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// An asset nobody has paid in yet has no ledger account: there is nothing of it to spend, though its network is healthy.
func TestExternalAPIAcceptedAssetWithoutAccountIsNotSpendable(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)
	fixture.Credit(t, db, fixture.NativeAssetID, "1")
	store := repositoriestest.NewExternalStore(t, db, fixture.BlockchainID)
	testutil.SeedDepositWallet(t, db, fixture.BlockchainID, "balance")

	balances, err := store.GetLedgerBalances(t.Context(), fixture.BlockchainID)
	if err != nil {
		t.Fatal(err)
	}
	if len(balances) != 2 {
		t.Fatalf("balances = %#v, want the native coin's and the token's", balances)
	}
	for _, balance := range balances {
		want, spendable := "0", false
		if balance.ChainAssetID == fixture.NativeAssetID {
			want, spendable = "1", true
		}
		if balance.Confirmed.String() != want || balance.Held.String() != "0" ||
			balance.Available.String() != want || balance.Spendable != spendable {
			t.Fatalf("balance = %#v, want %s available and spendable %t", balance, want, spendable)
		}
	}
}
