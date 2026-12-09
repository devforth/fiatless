package repositories_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/repositories/repositoriestest"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// Payouts of an active asset that are off, by its row or by its network's lane, are named as such.
func TestAWithdrawalOfAnAssetWhosePayoutsAreOffSaysSo(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedExternalAssetFixture(t, db, "bitcoin", durablePtr(8), ledger.AmountModelAtomicInteger)
	withdraw := func(store *repositories.SQLExternalAPIStore, asset uuid.UUID) error {
		_, err := store.CreateQueuedWithdrawal(context.Background(), repositoriestest.ExternalClaim("payouts-off-"+uuid.NewString()),
			repositories.CreateWithdrawalParams{
				ExternalID: testutil.NewExternalID(),
				AssetID:    asset, Amount: testutil.MustParseExactAmount("1"),
				DestinationAddress: externalBitcoinSignetP2WPKH,
				FeePolicy:          "normal", RequestedBy: "payouts-off-test",
			})
		return err
	}
	store := repositoriestest.NewExternalStore(t, db, fixture.NetworkID)
	if err := withdraw(store, fixture.AssetID); err != nil {
		t.Fatalf("a payout with payouts on: %v", err)
	}

	testutil.MustExec(t, db, `UPDATE chain_assets SET withdraw_enabled = false WHERE id = ?`,
		fixture.AssetID)
	if err := withdraw(store, fixture.AssetID); !errors.Is(err, repositories.ErrWithdrawalsOff) {
		t.Fatalf("a payout with the asset's payouts off = %v, want ErrWithdrawalsOff", err)
	}
	testutil.MustExec(t, db, `UPDATE chain_assets SET withdraw_enabled = true WHERE id = ?`,
		fixture.AssetID)

	laneOff, err := repositories.NewExternalAPIStore(repositories.NewSQLBlockchainRepository(db),
		[]uuid.UUID{fixture.NetworkID}, nil,
		[]repositories.RuntimeAssetCapability{{NetworkID: fixture.NetworkID, Standard: models.AssetStandardNative,
			DepositEnabled: true}})
	if err != nil {
		t.Fatal(err)
	}
	if err := withdraw(laneOff, fixture.AssetID); !errors.Is(err, repositories.ErrWithdrawalsOff) ||
		!strings.Contains(err.Error(), "runtime") {
		t.Fatalf("a payout with no payout lane = %v, want ErrWithdrawalsOff naming the runtime", err)
	}
	if err := withdraw(store, uuid.New()); !errors.Is(err, repositories.ErrAssetUnavailable) ||
		errors.Is(err, repositories.ErrWithdrawalsOff) {
		t.Fatalf("a payout of an unknown asset = %v, want only ErrAssetUnavailable", err)
	}
}
