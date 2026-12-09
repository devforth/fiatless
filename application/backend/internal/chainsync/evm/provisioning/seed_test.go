package provisioning_test

import (
	"context"
	"fmt"
	"os"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/builtins"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/evm/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/evm/runtimeconfig"
	chainprovisioning "github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/constants"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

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

func seededDB(t *testing.T) *gorm.DB {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	if err := builtins.Seed(context.Background(), repositories.NewRepositories(db)); err != nil {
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
		boundChainID, err := runtimeconfig.LoadEVMRuntimeIdentity(context.Background(), db, network.BlockchainID)
		if err != nil {
			t.Fatalf("load runtime identity for eip155:%d: %v", network.ChainID, err)
		}
		if boundChainID != network.ChainID {
			t.Fatalf("bound chain id = %d, want %d", boundChainID, network.ChainID)
		}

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

		// A claim reads the asset's own state, so the native asset must be provisioned withdrawable.
		var native models.CanonicalAsset
		if err := db.First(&native, "id = ?", wantAsset).Error; err != nil {
			t.Fatalf("load the native asset: %v", err)
		}
		if native.State != models.ChainAssetStateActive || !native.WithdrawEnabled || !native.DepositEnabled {
			t.Fatalf("native asset = %+v, want active + deposit/withdraw enabled", native)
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
