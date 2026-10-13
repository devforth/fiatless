package repositories_test

import (
	"testing"

	"fiatless/internal/testutil"
)

// Payouts on an EVM network wait while its scanner has stopped, and spendable says so.
func TestAnEVMBalanceIsNotSpendableWhileItsScannerHasStopped(t *testing.T) {
	const stream = "live:evm:canonical:v1"
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	fixture.credit(t, db, fixture.NativeAssetID, "10")
	requireBalance(t, runtimeBalances(t, db, fixture.BlockchainID)[fixture.NativeAssetID], "10", "10", true)
	for _, state := range testutil.UnhealthyCheckpoints {
		t.Run(state.Name, func(t *testing.T) {
			testutil.SetCheckpoint(t, db, fixture.BlockchainID, stream, state.Set)
			requireBalance(t, runtimeBalances(t, db, fixture.BlockchainID)[fixture.NativeAssetID], "10", "0", false)
			testutil.SetCheckpoint(t, db, fixture.BlockchainID, stream, testutil.HealthyCheckpoint)
			requireBalance(t, runtimeBalances(t, db, fixture.BlockchainID)[fixture.NativeAssetID], "10", "10", true)
		})
	}
}
