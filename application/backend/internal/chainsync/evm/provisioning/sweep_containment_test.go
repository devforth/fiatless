package provisioning_test

import (
	"context"
	"testing"

	"fiatless/internal/chainsync/evm/provisioning"
	chainprovisioning "fiatless/internal/chainsync/provisioning"
	"fiatless/internal/constants"
	"fiatless/internal/models"
)

func TestSeedEVMCanonicalKeepsSweepingDisabled(t *testing.T) {
	db := seededDB(t)
	sepolia := constants.GetEthereumBlockchainID(models.EthereumTestnetSepolia)
	networks := []provisioning.Network{{
		BlockchainID: sepolia, ChainID: 11155111,
		NativeDecimals: 18, RequiredConfirmations: 12,
	}}

	for attempt := 1; attempt <= 2; attempt++ {
		if err := provisioning.SeedEVMCanonical(context.Background(), db, networks, "sweep-containment-test"); err != nil {
			t.Fatalf("seed attempt %d: %v", attempt, err)
		}

		var state models.ChainAssetState
		assetID := chainprovisioning.DeriveCanonicalAssetID(sepolia, "native")
		if err := db.First(&state, "chain_asset_id = ?", assetID).Error; err != nil {
			t.Fatalf("load asset state after attempt %d: %v", attempt, err)
		}
		if state.SweepEnabled {
			t.Fatalf("sweep_enabled after attempt %d = true, want false", attempt)
		}
	}
}
