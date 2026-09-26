package app

import (
	"fmt"
	"testing"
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
