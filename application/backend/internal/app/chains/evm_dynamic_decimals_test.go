package chains

import (
	"context"
	"errors"
	"strings"
	"testing"

	"fiatless/internal/chainsync/evm/provisioning"
	evmruntime "fiatless/internal/chainsync/evm/runtime"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
	evm_wallet "fiatless/internal/wallets/evm"
	"fiatless/pkg/registry"
	"fiatless/pkg/wallet"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func TestValidateDynamicNativeDecimals(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name              string
		runtimeDecimals   int
		tokenDecimals     *int
		canonicalDecimals int
		wantError         string
	}{
		{name: "all representations agree", runtimeDecimals: 18, tokenDecimals: intPtr(18), canonicalDecimals: 18},
		{name: "metadata is not v1", runtimeDecimals: 6, tokenDecimals: intPtr(6), canonicalDecimals: 6, wantError: "v1 requires 18"},
		{name: "legacy token disagrees", runtimeDecimals: 18, tokenDecimals: intPtr(6), canonicalDecimals: 18, wantError: "metadata=18 legacy_token=6"},
		{name: "canonical asset disagrees", runtimeDecimals: 18, tokenDecimals: intPtr(18), canonicalDecimals: 6, wantError: "canonical_asset=6"},
		{name: "legacy token is missing", runtimeDecimals: 18, canonicalDecimals: 18, wantError: "has 0 legacy native tokens"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			chain := dynamicDecimalsFixture(t, test.runtimeDecimals, test.tokenDecimals, test.canonicalDecimals)
			// A built-in network beside it: its decimals are not the dynamic network's to fail.
			builtin := evmruntime.Network{BlockchainID: uuid.New(), ChainID: evmSepoliaChainID}
			dynamic := evmruntime.Network{BlockchainID: chain.dynamicRuntime[dynamicDecimalsChainID].blockchainID,
				ChainID: dynamicDecimalsChainID}

			kept, err := chain.validateDynamicNativeDecimals(context.Background(),
				[]evmruntime.Network{builtin, dynamic})
			if err != nil {
				t.Fatalf("validate native decimals: %v", err)
			}
			if test.wantError == "" {
				if len(kept) != 2 || len(chain.NetworkFailures()) != 0 {
					t.Fatalf("agreeing decimals kept %v, failures %v", kept, chain.NetworkFailures())
				}
				return
			}
			if len(kept) != 1 || kept[0] != builtin {
				t.Fatalf("kept %v, want only the other network", kept)
			}
			failures := chain.NetworkFailures()
			if len(failures) != 1 || !strings.Contains(failures[0].Error(), test.wantError) ||
				!strings.Contains(failures[0].Error(), "eip155:137") {
				t.Fatalf("failures = %v, want eip155:137 left out for %q", failures, test.wantError)
			}
			if chain.registry.GetEVMManagers()[dynamicDecimalsChainID] != nil {
				t.Fatal("the network left out is still registered, so every consumer still runs it")
			}
		})
	}
}

// Named as such: a runtime refusing an empty network set reads like a configuration bug.
func TestADisagreeingOnlyNetworkLeavesNothingToCompose(t *testing.T) {
	t.Parallel()
	chain := dynamicDecimalsFixture(t, 18, intPtr(6), 18)
	_, err := chain.validateDynamicNativeDecimals(context.Background(), []evmruntime.Network{{
		BlockchainID: chain.dynamicRuntime[dynamicDecimalsChainID].blockchainID, ChainID: dynamicDecimalsChainID,
	}})
	if !errors.Is(err, errNoEVMNetworkRemains) {
		t.Fatalf("validate the only network = %v, want nothing left to compose", err)
	}
}

const dynamicDecimalsChainID int64 = 137

func dynamicDecimalsFixture(t *testing.T, runtimeDecimals int, tokenDecimals *int, canonicalDecimals int) *evmChain {
	t.Helper()
	const chainID = dynamicDecimalsChainID

	db := testutil.NewPostgresDB(t)
	blockchainID := seedDynamicBindingNetwork(t, db, chainID)
	if tokenDecimals != nil {
		nativeCoinID := dynamicNativeCoinID(t, db, blockchainID)
		if err := db.Omit(clause.Associations).Create(&models.Token{
			ID: constants.DeriveTokenID(blockchainID, ""), CoinID: nativeCoinID,
			Type: models.TokenTypeNative, Name: "Polygon", Symbol: "POL",
			Decimals: *tokenDecimals, BlockchainID: blockchainID,
		}).Error; err != nil {
			t.Fatalf("create legacy native token: %v", err)
		}
	}
	if err := provisioning.SeedEVMCanonical(context.Background(), db, []provisioning.Network{{
		BlockchainID: blockchainID, ChainID: chainID,
		NativeDecimals: canonicalDecimals, RequiredConfirmations: 12,
	}}, "dynamic-decimals-test"); err != nil {
		t.Fatalf("seed canonical EVM config: %v", err)
	}

	chain := &evmChain{
		deps:     Deps{DB: db},
		registry: registry.NewRegistry(),
		dynamicRuntime: map[int64]dynamicEVMRuntime{
			chainID: {blockchainID: blockchainID, chainID: chainID, nativeDecimals: runtimeDecimals},
		},
	}
	if err := chain.registry.RegisterEVMManager(chainID, evm_wallet.NewWalletManager(
		wallet.NewBIP44KeyGenerator(dynamicTestMnemonic, ""), nil, blockchainID, 60,
	)); err != nil {
		t.Fatalf("register the dynamic network: %v", err)
	}
	return chain
}

func dynamicNativeCoinID(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) uuid.UUID {
	t.Helper()
	var blockchain models.Blockchain
	if err := db.First(&blockchain, "id = ?", blockchainID).Error; err != nil {
		t.Fatalf("load dynamic blockchain: %v", err)
	}
	var logicalChain models.Chain
	if err := db.First(&logicalChain, "id = ?", blockchain.ChainID).Error; err != nil {
		t.Fatalf("load dynamic logical chain: %v", err)
	}
	if logicalChain.NativeCoinID == nil {
		t.Fatal("dynamic logical chain has no native coin")
	}
	return *logicalChain.NativeCoinID
}

func intPtr(value int) *int { return &value }
