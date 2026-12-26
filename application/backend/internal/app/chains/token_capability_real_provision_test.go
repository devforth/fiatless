package chains

import (
	"strconv"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainids"
	tronruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/tron/runtime"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Every family with a token standard publishes it and its native coin as far as its lanes compose: a payout only with
// the payout lane on, a sweep with no setting at all.
func TestATokenStandardIsPublishedAsFarAsItsLanesCompose(t *testing.T) {
	t.Parallel()
	for _, family := range []struct {
		standard  models.AssetStandard
		networkID uuid.UUID
		payouts   string
		provision func(*testing.T, *gorm.DB, map[string]string) (PublicAssetCapabilityProvider, error)
	}{
		{models.AssetStandardTronTRC20, chainids.GetTronBlockchainID(models.TronTestnetNile), "TRON_OUTBOUND_ENABLED",
			func(t *testing.T, db *gorm.DB, settings map[string]string) (PublicAssetCapabilityProvider, error) {
				return provisionTronChain(t, db, startTronCompositionNode(t, tronruntime.NileReference), settings)
			}},
		{models.AssetStandardEVMERC20, chainids.GetEthereumBlockchainID(models.EthereumTestnetSepolia),
			"EVM_OUTBOUND_ENABLED",
			func(t *testing.T, db *gorm.DB, settings map[string]string) (PublicAssetCapabilityProvider, error) {
				return provisionEVMChain(t, db, evmCompositionNode(t), settings)
			}},
		{models.AssetStandardSolanaSPL, chainids.GetSolanaBlockchainID(models.SolanaDevnet), "SOLANA_OUTBOUND_ENABLED",
			func(t *testing.T, db *gorm.DB, settings map[string]string) (PublicAssetCapabilityProvider, error) {
				return provisionSolanaChain(t, db, solanaCompositionNode(t), settings)
			}},
	} {
		for _, payouts := range []bool{false, true} {
			t.Run(string(family.standard)+", payouts "+strconv.FormatBool(payouts), func(t *testing.T) {
				db := testutil.NewPostgresDB(t)
				seedBuiltinBindingNetworks(t, db)
				chain, err := family.provision(t, db, map[string]string{family.payouts: strconv.FormatBool(payouts)})
				if err != nil {
					t.Fatalf("provision: %v", err)
				}
				if published := chain.PublicAssetCapabilities(); len(published) != 2 {
					t.Fatalf("published %+v, want the native coin and %s alone", published, family.standard)
				}
				for _, standard := range []models.AssetStandard{models.AssetStandardNative, family.standard} {
					if got := capabilityFor(t, chain, standard); got.NetworkID != family.networkID || !got.DepositEnabled ||
						got.WithdrawalEnabled != payouts || !got.SweepEnabled {
						t.Errorf("%s is published as %+v, want network %s, deposits, sweeps, and payouts %t",
							standard, got, family.networkID, payouts)
					}
				}
			})
		}
	}
}
