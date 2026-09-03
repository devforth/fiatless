package provisioning_test

import (
	"context"
	"fmt"
	"os"
	"testing"

	"fiatless/internal/chainsync/evm/provisioning"
	"fiatless/internal/chainsync/evm/runtimeconfig"
	chainprovisioning "fiatless/internal/chainsync/provisioning"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"

	"gorm.io/gorm"
)

func TestMain(m *testing.M) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		fmt.Fprintln(os.Stderr, "start shared postgres:", err)
		os.Exit(1)
	}
	code := m.Run()
	cleanup()
	os.Exit(code)
}

// seededDB returns a migrated database with the standard reference data
// (coins/chains/blockchains) the seeder resolves its native coin FK from.
func seededDB(t *testing.T) *gorm.DB {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	if err := constants.InitDatabaseData(context.Background(), repositories.NewRepositories(db)); err != nil {
		t.Fatalf("init reference data: %v", err)
	}
	return db
}

func TestSeedEVMCanonicalSatisfiesRuntimeStartupLoaders(t *testing.T) {
	db := seededDB(t)
	sepolia := constants.GetEthereumBlockchainID(models.EthereumTestnetSepolia)
	bscTestnet := constants.GetBSCBlockchainID(models.BSCTestnet)
	networks := []provisioning.Network{
		{BlockchainID: sepolia, ChainID: 11155111, NativeDecimals: 18, RequiredConfirmations: 12},
		{BlockchainID: bscTestnet, ChainID: 97, NativeDecimals: 18, RequiredConfirmations: 15},
	}

	if err := provisioning.SeedEVMCanonical(context.Background(), db, networks, "seed-test"); err != nil {
		t.Fatalf("seed canonical EVM config: %v", err)
	}

	for _, network := range networks {
		// LoadEVMRuntimeIdentity is the first gate NewBundle hits.
		boundChainID, err := runtimeconfig.LoadEVMRuntimeIdentity(context.Background(), db, network.BlockchainID)
		if err != nil {
			t.Fatalf("load runtime identity for eip155:%d: %v", network.ChainID, err)
		}
		if boundChainID != network.ChainID {
			t.Fatalf("bound chain id = %d, want %d", boundChainID, network.ChainID)
		}

		// LoadEVMRuntimeSnapshot exercises the allowlist revision, canonical
		// native asset, decoder, confirmation policy and its head together.
		snapshot, err := runtimeconfig.LoadEVMRuntimeSnapshot(context.Background(), db, network.BlockchainID)
		if err != nil {
			t.Fatalf("load runtime snapshot for eip155:%d: %v", network.ChainID, err)
		}
		if snapshot.Assets.Revision != 1 {
			t.Fatalf("allowlist revision = %d, want 1", snapshot.Assets.Revision)
		}
		wantAsset := chainprovisioning.DeriveCanonicalAssetID(network.BlockchainID, "native")
		if snapshot.Assets.Native.ChainAssetID != wantAsset {
			t.Fatalf("native asset id = %s, want deterministic %s", snapshot.Assets.Native.ChainAssetID, wantAsset)
		}
		if snapshot.Policy.Version != 1 {
			t.Fatalf("confirmation policy version = %d, want 1", snapshot.Policy.Version)
		}
		if _, err := snapshot.Assets.Decoder(); err != nil {
			t.Fatalf("native decoder: %v", err)
		}

		// The native asset is provisioned withdrawable so the outbound worker's
		// Claim (which joins chain_asset_states) can lease a queued withdrawal.
		var state models.ChainAssetState
		if err := db.First(&state, "chain_asset_id = ?", wantAsset).Error; err != nil {
			t.Fatalf("load asset state: %v", err)
		}
		if state.State != models.ChainAssetStateActive || !state.WithdrawEnabled || !state.DepositEnabled {
			t.Fatalf("asset state = %+v, want active + deposit/withdraw enabled", state)
		}
	}
}

func TestSeedEVMCanonicalIsIdempotent(t *testing.T) {
	db := seededDB(t)
	sepolia := constants.GetEthereumBlockchainID(models.EthereumTestnetSepolia)
	networks := []provisioning.Network{
		{BlockchainID: sepolia, ChainID: 11155111, NativeDecimals: 18, RequiredConfirmations: 12},
	}

	for attempt := 0; attempt < 3; attempt++ {
		if err := provisioning.SeedEVMCanonical(context.Background(), db, networks, "seed-test"); err != nil {
			t.Fatalf("seed attempt %d: %v", attempt, err)
		}
	}

	counts := map[string]int64{}
	for _, spec := range []struct {
		label string
		model any
	}{
		{"chain_runtime_identities", &models.ChainRuntimeIdentity{}},
		{"asset_allowlist_revisions", &models.AssetAllowlistRevision{}},
		{"chain_assets", &models.CanonicalAsset{}},
		{"chain_asset_states", &models.ChainAssetState{}},
		{"confirmation_policies", &models.ConfirmationPolicy{}},
		{"confirmation_policy_heads", &models.ConfirmationPolicyHead{}},
	} {
		var count int64
		if err := db.Model(spec.model).Where("blockchain_id = ?", sepolia).Count(&count).Error; err != nil {
			t.Fatalf("count %s: %v", spec.label, err)
		}
		counts[spec.label] = count
	}
	for label, count := range counts {
		if count != 1 {
			t.Fatalf("idempotent seed produced %d rows in %s, want 1", count, label)
		}
	}
}
