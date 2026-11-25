package chains

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	tronruntime "fiatless/internal/chainsync/tron/runtime"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/internal/ops"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"
)

type listedToken struct {
	name, destination string
	networkID         uuid.UUID
	standard          models.AssetStandard
	contract, coin    string
	decimals          int
	liveTask          string
	chain             PublicAssetCapabilityProvider
}

// The CLI's listing, as the runtime role the binary connects with.
func listWhileRunning(t *testing.T, db *gorm.DB, token listedToken) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	admitted, err := ops.AdmitAsset(ctx, db, ops.AdmitAssetRequest{
		BlockchainID: token.networkID, Standard: token.standard, Contract: token.contract,
		Decimals: token.decimals, Describer: testutil.TokenContract{Decimals: token.decimals}, Coin: token.coin,
		Operator: "listing@example.com", Reason: "pilot listing while running",
	})
	if err != nil {
		t.Fatalf("admit %s: %v", token.name, err)
	}
	if admitted.Revision != 2 {
		t.Fatalf("admitting %s published revision %d, want 2", token.name, admitted.Revision)
	}
	if _, err := ops.EnableAsset(ctx, db, ops.EnableAssetRequest{
		BlockchainID: token.networkID, ChainAssetID: admitted.ChainAssetID, Deposit: true, Withdraw: true,
		Operator: "listing@example.com", Reason: "pilot listing while running", VerificationSource: "explorer",
	}); err != nil {
		t.Fatalf("enable %s: %v", token.name, err)
	}
	return admitted.ChainAssetID
}

func liveRevisionOf(
	t *testing.T, chain PublicAssetCapabilityProvider, networkID uuid.UUID, standard models.AssetStandard,
) int64 {
	t.Helper()
	for _, capability := range chain.PublicAssetCapabilities() {
		if capability.NetworkID == networkID && capability.Standard == standard {
			if capability.LiveRevision == nil {
				t.Fatalf("the %s capability on %s reports no live revision", standard, networkID)
			}
			return capability.LiveRevision()
		}
	}
	t.Fatalf("no %s capability on %s", standard, networkID)
	return 0
}

func createListedPayout(store *repositories.SQLExternalAPIStore, assetID uuid.UUID, destination, label string) error {
	_, err := store.CreateQueuedWithdrawal(context.Background(), admissionClaim(label),
		repositories.CreateWithdrawalParams{
			AssetID: assetID, Amount: testutil.MustParseExactAmount("1"),
			DestinationAddress: destination, DestinationType: string(models.WithdrawalDestinationAddress),
			FeePolicy: string(models.WithdrawalFeePolicyNormal), RequestedBy: "listing-while-running",
		})
	return err
}

func createListedWallet(store *repositories.SQLExternalAPIStore, networkID, assetID uuid.UUID, label string) error {
	_, err := store.CreateQueuedDepositWallet(context.Background(), admissionClaim(label),
		repositories.CreateDepositWalletParams{
			NetworkID: networkID, ExternalID: label, AssetIDs: []uuid.UUID{assetID},
			RequestedBy: "listing-while-running",
		})
	return err
}

// The pilot lists its tokens on running deployments; each network reopens on its own scanner's adoption.
func TestAListingWhileRunningReopensItsNetworkOnceItsScannerAdopts(t *testing.T) {
	t.Parallel()
	owner := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, owner)
	db := runtimeRoleDB(t, owner)

	sepoliaTip, bscTip := &atomic.Int64{}, &atomic.Int64{}
	sepoliaTip.Store(100)
	bscTip.Store(100)
	evm, err := provisionEVMChain(t, db, evmCompositionNodeAt(t, evmSepoliaChainID, sepoliaTip), map[string]string{
		"BSC_WALLET_MNEMONIC":  dynamicTestMnemonic,
		"BSC_NODE_URL":         evmCompositionNodeAt(t, evmBSCTestnetChainID, bscTip),
		"EVM_OUTBOUND_ENABLED": "true",
		"EVM_OUTBOUND_POLICIES_JSON": "[" + validEVMOutboundPolicyJSON(evmSepoliaChainID) + "," +
			validEVMOutboundPolicyJSON(evmBSCTestnetChainID) + "]",
	})
	if err != nil {
		t.Fatalf("provision EVM: %v", err)
	}
	tron, err := provisionTronChain(t, db, startTronCompositionNode(t, tronruntime.NileReference),
		map[string]string{"TRON_OUTBOUND_ENABLED": "true"})
	if err != nil {
		t.Fatalf("provision Tron: %v", err)
	}
	store := publicAPIStore(t, db, true, []Chain{evm, tron})

	sepolia := constants.GetEthereumBlockchainID(models.EthereumTestnetSepolia)
	tokens := []listedToken{
		{
			name: "BSC USDC", networkID: constants.GetBSCBlockchainID(models.BSCTestnet),
			standard: models.AssetStandardEVMERC20, contract: "0x64544969ed7ebf5f083679233325356ebe738930",
			coin: "usdc", decimals: 18, destination: "0x52908400098527886E0F7030069857D2E4169EE7", chain: evm,
		},
		{
			name: "Tron USDT", networkID: constants.GetTronBlockchainID(models.TronTestnetNile),
			standard: models.AssetStandardTronTRC20, contract: "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t",
			coin: "usdt", decimals: 6, destination: "TLa2f6VPqDgRE67v1736s7bJ8Ray5wYjU7", chain: tron,
		},
	}
	tokens[0].liveTask = "canonical-evm-live-" + tokens[0].networkID.String()
	tokens[1].liveTask = "canonical-tron-live-" + tokens[1].networkID.String()

	for _, token := range tokens {
		t.Run(token.name, func(t *testing.T) {
			native := nativeAssetID(token.networkID)
			listed := listWhileRunning(t, db, token)

			// Until the scanner's next tick its decoder lacks the token: the API says so, as the listing does.
			early := createListedPayout(store, native, token.destination, token.name+"-early")
			requireRuntimeRefusal(t, early, token.name+" network payout before its scanner adopted the listing")
			if !strings.Contains(early.Error(), "decodes allowlist revision 1, asset is at 2") {
				t.Fatalf("the early payout was refused by another gate: %v", early)
			}

			live, ok := taskNamed(token.chain.(TaskProvider).Tasks(), token.liveTask)
			if !ok {
				t.Fatalf("no task %s", token.liveTask)
			}
			if err := live.Do(context.Background()); err != nil {
				t.Fatalf("live tick across the listing: %v", err)
			}

			for label, assetID := range map[string]uuid.UUID{"native": native, "token": listed} {
				if err := createListedPayout(store, assetID, token.destination, token.name+"-payout-"+label); err != nil {
					t.Fatalf("%s %s payout after the scanner adopted the listing: %v", token.name, label, err)
				}
				if err := createListedWallet(store, token.networkID, assetID, token.name+"-wallet-"+label); err != nil {
					t.Fatalf("%s %s deposit wallet after the scanner adopted the listing: %v", token.name, label, err)
				}
			}
			for _, standard := range []models.AssetStandard{models.AssetStandardNative, token.standard} {
				if got := liveRevisionOf(t, token.chain, token.networkID, standard); got != 2 {
					t.Fatalf("%s live revision after the tick = %d, want the adopted 2", standard, got)
				}
			}
			published := 0
			listing, err := store.ListAssets(context.Background(), repositories.AssetListQuery{
				NetworkID: &token.networkID, Limit: 10,
			})
			if err != nil {
				t.Fatalf("list assets: %v", err)
			}
			for _, record := range listing {
				if record.DepositEnabled && record.WithdrawEnabled {
					published++
				}
			}
			if published != 2 {
				t.Fatalf("the listing advertises %d payable assets on %s, want native and %s", published,
					token.networkID, token.name)
			}
		})
	}

	// Another network on the same runtime keeps its own revision: one network's adoption is not another's.
	if got := liveRevisionOf(t, evm, sepolia, models.AssetStandardNative); got != 1 {
		t.Fatalf("Sepolia's live revision moved to %d with BSC's listing", got)
	}
	if err := createListedPayout(store, nativeAssetID(sepolia), "0x52908400098527886E0F7030069857D2E4169EE7",
		"sepolia-after"); err != nil {
		t.Fatalf("a listing on BSC closed Sepolia: %v", err)
	}
}
