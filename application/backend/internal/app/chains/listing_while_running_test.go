package chains

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	tronruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/tron/runtime"
	"github.com/devforth/fiatless/application/backend/internal/constants"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

type listedToken struct {
	name, destination string
	networkID         uuid.UUID
	standard          models.AssetStandard
	contract, coin    string
	// A Solana mint's, else "".
	tokenProgram string
	decimals     int
	liveTask     string
	chain        PublicAssetCapabilityProvider
}

// The CLI's listing, as the runtime role the binary connects with.
func listWhileRunning(t *testing.T, db *gorm.DB, token listedToken) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	admitted, err := ops.AdmitAsset(ctx, db, ops.AdmitAssetRequest{
		BlockchainID: token.networkID, Standard: token.standard, Contract: token.contract,
		TokenProgram: token.tokenProgram,
		Decimals:     token.decimals, Describer: testutil.TokenContract{Decimals: token.decimals}, Coin: token.coin,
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

func createListedPayout(store *repositories.SQLExternalAPIStore, assetID uuid.UUID, destination, label string) error {
	_, err := store.CreateQueuedWithdrawal(context.Background(), admissionClaim(label),
		repositories.CreateWithdrawalParams{
			ExternalID: testutil.NewExternalID(),
			AssetID:    assetID, Amount: testutil.MustParseExactAmount("1"),
			DestinationAddress: destination,
			FeePolicy:          string(models.WithdrawalFeePolicyNormal), RequestedBy: "listing-while-running",
		})
	return err
}

func createListedWallet(store *repositories.SQLExternalAPIStore, networkID, assetID uuid.UUID, label string) error {
	_, err := store.CreateDepositWallet(context.Background(), admissionClaim(label),
		repositories.CreateDepositWalletParams{
			NetworkID: networkID, ExternalID: label, AssetIDs: []uuid.UUID{assetID},
			RequestedBy: "listing-while-running",
		})
	return err
}

// The pilot lists its tokens on running deployments; no network closes while its scanner adopts the listing.
func TestAListingWhileRunningKeepsItsNetworkOpen(t *testing.T) {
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
	})
	if err != nil {
		t.Fatalf("provision EVM: %v", err)
	}
	tron, err := provisionTronChain(t, db, startTronCompositionNode(t, tronruntime.NileReference),
		map[string]string{"TRON_OUTBOUND_ENABLED": "true"})
	if err != nil {
		t.Fatalf("provision Tron: %v", err)
	}
	store := publicAPIStore(t, db, []Chain{evm, tron})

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

			// Before the scanner's next tick: the commands take both assets.
			for label, assetID := range map[string]uuid.UUID{"native": native, "token": listed} {
				if err := createListedPayout(store, assetID, token.destination, token.name+"-payout-"+label); err != nil {
					t.Fatalf("%s %s payout right after the listing: %v", token.name, label, err)
				}
				if err := createListedWallet(store, token.networkID, assetID, token.name+"-wallet-"+label); err != nil {
					t.Fatalf("%s %s deposit wallet right after the listing: %v", token.name, label, err)
				}
			}
			var taken int64
			if err := db.Raw(`SELECT (SELECT count(*) FROM withdrawals WHERE blockchain_id = @network) +
				(SELECT count(*) FROM deposit_wallet_requested_assets WHERE blockchain_id = @network)`,
				map[string]any{"network": token.networkID}).Scan(&taken).Error; err != nil {
				t.Fatal(err)
			}
			if taken != 4 {
				t.Fatalf("%s took %d payouts and requested assets, want four", token.name, taken)
			}

			live, ok := taskNamed(token.chain.(TaskProvider).Tasks(), token.liveTask)
			if !ok {
				t.Fatalf("no task %s", token.liveTask)
			}
			if err := live.Do(context.Background()); err != nil {
				t.Fatalf("live tick across the listing: %v", err)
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

	if err := createListedPayout(store, nativeAssetID(sepolia), "0x52908400098527886E0F7030069857D2E4169EE7",
		"sepolia-after"); err != nil {
		t.Fatalf("a listing on BSC closed Sepolia: %v", err)
	}
}
