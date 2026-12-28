package repositories_test

import (
	"errors"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/rates"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/repositories/repositoriestest"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// A held Bitcoin payment is sent to an address of its own network, written as the install writes it, that is not the
// install's own.
func TestAHeldBitcoinPaymentIsSentToAnAddress(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	paid := testutil.SeedExternalAssetFixture(t, db, "bitcoin", new(8), ledger.AmountModelAtomicInteger)
	testutil.SeedRuntimeIdentity(t, db, paid.NetworkID, "bip122", "1")
	testutil.SeedConfirmationPolicy(t, db, paid.NetworkID, 1)
	testutil.MustExec(t, db, `INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
		VALUES (gen_random_uuid(), ?, 7, 'held-7', 'held-6', now(), 'canonical')`, paid.NetworkID)
	priceAsset(t, db, paid.AssetID, "1")
	f := heldFixture{DB: db, asset: paid.AssetID, wallet: testutil.SeedDepositWallet(t, db, paid.NetworkID, "held-customer"),
		store: repositoriestest.NewExternalStore(t, db, paid.NetworkID).PriceWith(rates.FreshUSDPrices(rates.DefaultPolicy()))}
	const wide = "1000000"
	setPayoutApproval(t, db, "auto", wide, wide, wide, 1000, 1000)
	setNewAddressBudget(t, db, wide)

	hold := f.held(t, "0.5")
	const mainnet, shop = "bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t4", "tb1qw508d6qejxtdg4y5r3zarvary0c5xw7kxpjzsx"
	if _, err := f.answer(t, hold, mainnet); err == nil || errors.Is(err, repositories.ErrAssetUnavailable) {
		t.Fatalf("a send to another network's address = %v, want the address refused", err)
	}
	f.says(t, "a send", hold, "TB1QW508D6QEJXTDG4Y5R3ZARVARY0C5XW7KXPJZSX", "sending "+shop)
	f.says(t, "the same send again", hold, shop, "sending "+shop)
}
