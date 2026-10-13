package app

import (
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"

	"fiatless/internal/constants"
	"fiatless/internal/models"
)

// For the readiness test in app_test: the server imports app, so only an external package can serve /readyz.
func ComposeWithAChainAndANetworkLeftOut(t *testing.T) *App {
	t.Helper()
	admin := composeEnvironment(t, bitcoinGenesisNode(t, signetGenesis))
	newDynamicEVMFixture(t, admin, healthyEVMChainID, misconfiguredEVMChainID)
	t.Setenv(fmt.Sprintf("APP_INDEXER_KEY_%d", misconfiguredEVMChainID), "")
	t.Setenv("BITCOIN_WALLET_ADDRESS_TYPE", "bech32")
	return composeApp(t)
}

const HealthyEVMChainID = healthyEVMChainID

// One start runs Bitcoin, built-in Sepolia and a dynamic EVM network, so each holds a scanner checkpoint;
// boot starts again over that database with the environment as the caller left it.
func StartedOnceWithThreeNetworks(t *testing.T) (boot func() *App) {
	t.Helper()
	admin := composeEnvironment(t, bitcoinGenesisNode(t, signetGenesis))
	fixture := newDynamicEVMFixture(t, admin, healthyEVMChainID)
	head := &atomic.Int64{}
	head.Store(100)
	t.Setenv("ETHEREUM_WALLET_MNEMONIC", compositionMnemonic)
	t.Setenv("ETHEREUM_NODE_URL", evmTestNode(t, sepoliaChainID, head))
	t.Setenv("ETHERSCAN_API_KEY", "app-indexer-key")
	t.Setenv("ETHERSCAN_BASE_URL", fixture.indexer)
	first := composeApp(t)
	if len(first.ChainFailures) != 0 {
		t.Fatalf("the first start left out %v", first.ChainFailures)
	}
	for _, chain := range first.Chains {
		closeChain(chain)
	}
	for _, network := range []uuid.UUID{
		constants.GetBitcoinBlockchainID(models.BitcoinSignet), evmNetworkID(sepoliaChainID), evmNetworkID(healthyEVMChainID),
	} {
		if countWhere(t, admin, "chain_sync_checkpoints", network) == 0 {
			t.Fatalf("the first start left network %s no scanner checkpoint", network)
		}
	}
	return func() *App { return composeApp(t) }
}
