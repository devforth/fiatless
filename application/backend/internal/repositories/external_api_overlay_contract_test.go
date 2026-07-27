package repositories_test

import (
	"testing"

	"fiatless/internal/ledger"
	"fiatless/internal/testutil"
)

func TestExternalAPIRequestedAssetWithoutAccountIsNotSpendable(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedExternalAssetFixture(t, db, "ethereum", durablePtr(18), ledger.AmountModelAtomicInteger)
	store := newExternalStore(t, db, fixture.NetworkID)
	walletID := seedBalanceWallet(t, db, defaultExternalProjectID, fixture.NetworkID, fixture.AssetID)

	balances, err := store.GetDepositWalletBalances(t.Context(), defaultExternalProjectID, walletID)
	if err != nil {
		t.Fatal(err)
	}
	if len(balances) != 1 || balances[0].ChainAssetID != fixture.AssetID ||
		balances[0].Confirmed.String() != "0" || balances[0].Held.String() != "0" ||
		balances[0].Available.String() != "0" || balances[0].Spendable {
		t.Fatalf("requested-only asset balance = %#v", balances)
	}
}
