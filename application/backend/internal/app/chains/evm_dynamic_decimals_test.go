package chains

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/evm/provisioning"
	evmruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/evm/runtime"
	"github.com/devforth/fiatless/application/backend/internal/registry"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/wallet"
	evm_wallet "github.com/devforth/fiatless/application/backend/internal/wallets/evm"

	"github.com/google/uuid"
)

func TestValidateDynamicNativeDecimals(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name              string
		runtimeDecimals   int
		canonicalDecimals int
		wantError         string
	}{
		{name: "metadata and canonical asset agree", runtimeDecimals: 18, canonicalDecimals: 18},
		{name: "metadata is not v1", runtimeDecimals: 6, canonicalDecimals: 6, wantError: "v1 requires 18"},
		{name: "canonical asset disagrees", runtimeDecimals: 18, canonicalDecimals: 6, wantError: "metadata=18 canonical_asset=6"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			chain := dynamicDecimalsFixture(t, test.runtimeDecimals, test.canonicalDecimals)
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
	chain := dynamicDecimalsFixture(t, 18, 6)
	_, err := chain.validateDynamicNativeDecimals(context.Background(), []evmruntime.Network{{
		BlockchainID: chain.dynamicRuntime[dynamicDecimalsChainID].blockchainID, ChainID: dynamicDecimalsChainID,
	}})
	if !errors.Is(err, errNoEVMNetworkRemains) {
		t.Fatalf("validate the only network = %v, want nothing left to compose", err)
	}
}

const dynamicDecimalsChainID int64 = 137

func dynamicDecimalsFixture(t *testing.T, runtimeDecimals, canonicalDecimals int) *evmChain {
	t.Helper()
	const chainID = dynamicDecimalsChainID

	db := testutil.NewPostgresDB(t)
	blockchainID := seedDynamicBindingNetwork(t, db, chainID)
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
