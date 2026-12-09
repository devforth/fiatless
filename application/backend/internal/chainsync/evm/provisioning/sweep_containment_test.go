package provisioning_test

import (
	"context"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/evm/provisioning"
	chainprovisioning "github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/constants"
	"github.com/devforth/fiatless/application/backend/internal/models"
)

// An asset sweeps only on its policy row, which provisioning never writes.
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

		var policies int64
		assetID := chainprovisioning.DeriveCanonicalAssetID(sepolia, "native")
		if err := db.Raw(`SELECT count(*) FROM chain_sweep_policies WHERE chain_asset_id = ?`, assetID).
			Scan(&policies).Error; err != nil {
			t.Fatalf("read the sweep policies after attempt %d: %v", attempt, err)
		}
		if policies != 0 {
			t.Fatalf("provisioning wrote %d sweep policies after attempt %d, want none", policies, attempt)
		}
	}
}
