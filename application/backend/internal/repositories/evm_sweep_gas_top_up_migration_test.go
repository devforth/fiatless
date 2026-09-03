package repositories_test

import (
	"testing"

	"fiatless/internal/testutil"
)

// TestEVMSweepGasTopUpMigration33KeepsSweepingDisabled proves the surface is
// inert. It adds the ability to execute a two-leg sweep and grants no project
// the right to run one.
func TestEVMSweepGasTopUpMigration33KeepsSweepingDisabled(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)

	var enabled int64
	if err := db.Raw(`
		SELECT count(*)
		  FROM chain_asset_states
		 WHERE blockchain_id = ? AND sweep_enabled
	`, fixture.BlockchainID).Scan(&enabled).Error; err != nil {
		t.Fatal(err)
	}
	if enabled != 0 {
		t.Fatalf("sweep-enabled assets = %d, want none", enabled)
	}
}
