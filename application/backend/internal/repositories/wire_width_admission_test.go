package repositories_test

import (
	"context"
	"errors"
	"math/big"
	"testing"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm/clause"

	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/repositories/repositoriestest"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// The decimal string of atomic units at the asset's decimals.
func atomicAsAmount(atomic *big.Int, decimals int) string {
	return new(big.Rat).SetFrac(atomic, new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals)), nil)).
		FloatString(decimals)
}

// Codex F13: admission refuses an amount past what one transfer of the asset carries on its chain (it would wait
// forever) and admits the most it carries, TRC-20's 256-bit word included.
func TestAPayoutPastItsChainsWireWidthIsRefusedAtRequestTime(t *testing.T) {
	t.Parallel()
	one := big.NewInt(1)
	word := new(big.Int).Sub(new(big.Int).Lsh(one, 256), one)
	int64Max := new(big.Int).SetUint64(1<<63 - 1)
	uint64Max := new(big.Int).SetUint64(1<<64 - 1)
	for _, family := range []struct {
		chain, standard, destination string
		decimals                     int
		max                          *big.Int
	}{
		{"ethereum", "native", "0x52908400098527886E0F7030069857D2E4169EE7", 18, word},
		{"tron", "native", "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t", 6, int64Max},
		{"tron", "tron_trc20", "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t", 18, word},
		{"bitcoin", "native", externalBitcoinSignetP2WPKH, 8, int64Max},
		{"xrpl", "native", "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh", 6, int64Max},
		{"solana", "native", "9WzDXwBbmkg8ZTbNMqUxvQRAyrZzDsGYdLVL9zYtAWWM", 9, uint64Max},
	} {
		t.Run(family.chain+"/"+family.standard, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			fixture := testutil.SeedExternalAssetFixture(t, db, family.chain, durablePtr(family.decimals),
				ledger.AmountModelAtomicInteger)
			asset := fixture.AssetID
			if family.standard != "native" {
				asset = uuid.New()
				if err := db.Omit(clause.Associations).Create(&models.CanonicalAsset{
					ID: asset, CoinID: fixture.CoinID, BlockchainID: fixture.NetworkID,
					AssetKey: "tron:trc20:TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t", Standard: models.AssetStandard(family.standard),
					AmountModel: ledger.AmountModelAtomicInteger, Decimals: durablePtr(family.decimals),
					Identity:           datatypes.JSON([]byte(`{"contract_address":"TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"}`)),
					RegisteredRevision: 1,
					State:              models.ChainAssetStateActive, DepositEnabled: true, WithdrawEnabled: true,
					VerifiedPosition: new(int64(1)), Verification: datatypes.JSON([]byte(`{"test":true}`)),
				}).Error; err != nil {
					t.Fatal(err)
				}
			}
			if got := ledger.MaxTransferAtomic(family.chain, family.standard); got.Cmp(family.max) != 0 {
				t.Fatalf("the helper's maximum is %s, want %s", got, family.max)
			}
			store := repositoriestest.NewExternalStore(t, db, fixture.NetworkID)
			pay := func(atomic *big.Int) (repositories.StoredCommandResponse, error) {
				amount := atomicAsAmount(atomic, family.decimals)
				return store.CreateQueuedWithdrawal(context.Background(), bodyClaim("k-"+amount, amount),
					repositories.CreateWithdrawalParams{
						ExternalID: testutil.NewExternalID(),
						AssetID:    asset, Amount: testutil.MustParseExactAmount(amount),
						DestinationAddress: family.destination, FeePolicy: "normal",
						RequestedBy: "wire-width-test",
					})
			}
			if stored, err := pay(new(big.Int).Add(family.max, one)); !errors.Is(err, repositories.ErrExternalAPIInvalid) {
				t.Fatalf("one atomic unit past the maximum = %+v, %v; want ErrExternalAPIInvalid", stored, err)
			}
			if payouts := countRows(t, db, `SELECT count(*) FROM withdrawals`); payouts != 0 {
				t.Fatalf("%d payouts were queued past the wire width", payouts)
			}
			if stored, err := pay(family.max); err != nil || stored.StatusCode != 202 {
				t.Fatalf("the maximum = %+v, %v; want it queued", stored, err)
			}
			if family.standard == "tron_trc20" {
				above := new(big.Int).Add(int64Max, big.NewInt(2))
				if stored, err := pay(above); err != nil || stored.StatusCode != 202 {
					t.Fatalf("a TRC-20 amount above 2^63 = %+v, %v; want it queued", stored, err)
				}
			}
		})
	}
}
