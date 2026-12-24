package chains

import (
	"maps"
	"testing"

	"github.com/google/uuid"

	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/registry"
	"github.com/devforth/fiatless/application/backend/internal/wallet"
	evm_wallet "github.com/devforth/fiatless/application/backend/internal/wallets/evm"
)

// One count for each network in both modes: Ethereum's 64, BSC's 12 and 12 for a network that is not built in.
func TestEveryEVMNetworkSeedsItsDocumentedDepthInBothModes(t *testing.T) {
	t.Parallel()
	const dynamic = int64(8453)
	for mode, builtin := range map[config.Mode][2]int64{
		config.ModeMainnet: {1, 56}, config.ModeTestnet: {evmSepoliaChainID, 97},
	} {
		chain := &evmChain{cfg: evmConfig{Mode: mode}, registry: registry.NewRegistry()}
		for _, chainID := range []int64{builtin[0], builtin[1], dynamic} {
			if err := chain.registry.RegisterEVMManager(chainID, evm_wallet.NewWalletManager(
				wallet.NewBIP44KeyGenerator(dynamicTestMnemonic, ""), nil, uuid.New(), wallet.EthereumCoinType,
			)); err != nil {
				t.Fatal(err)
			}
		}
		seeded := map[int64]int64{}
		for _, seed := range chain.canonicalSeedNetworks() {
			seeded[seed.ChainID] = seed.RequiredConfirmations
		}
		if want := map[int64]int64{builtin[0]: 64, builtin[1]: 12, dynamic: 12}; !maps.Equal(seeded, want) {
			t.Fatalf("%s seeds %v, want %v", mode, seeded, want)
		}
	}
}
