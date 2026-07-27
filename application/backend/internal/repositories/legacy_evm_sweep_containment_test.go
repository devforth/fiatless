package repositories_test

import (
	"context"
	"testing"
	"time"

	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func TestLegacyEVMSweepMigrationFailsClosed(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	testutil.ApplyDownMigrationsFrom(t, db, 13)

	evm := seedExternalAssetFixture(t, db, "ethereum", durablePtr(18), ledger.AmountModelAtomicInteger)
	otherNamespace := seedExternalAssetFixture(t, db, "tron", durablePtr(6), ledger.AmountModelAtomicInteger)
	unbound := seedExternalAssetFixture(t, db, "solana", durablePtr(9), ledger.AmountModelAtomicInteger)
	seedSweepRuntimeIdentity(t, db, evm.NetworkID, "eip155", "11155111")
	seedSweepRuntimeIdentity(t, db, otherNamespace.NetworkID, "tron", "nile")

	testutil.ApplyUpMigrationsFrom(t, db, 13)
	assertSweepCapability(t, db, evm.AssetID, false)
	assertSweepCapability(t, db, otherNamespace.AssetID, true)
	assertSweepCapability(t, db, unbound.AssetID, true)

	store := newExternalStore(t, db, evm.NetworkID)
	assets, err := store.ListAssets(
		context.Background(), defaultExternalProjectID,
		repositories.AssetListQuery{Limit: 10},
	)
	if err != nil {
		t.Fatalf("list migrated EVM assets: %v", err)
	}
	if len(assets) != 1 || assets[0].ID != evm.AssetID || assets[0].SweepEnabled {
		t.Fatalf("public asset capability = %#v, want one EVM asset with sweep=false", assets)
	}

	// The down migration is intentionally irreversible: rolling application
	// code back must not silently restore the unsafe money-movement capability.
	// Migration 15 also intentionally refuses rollback while any EVM withdrawal
	// capability remains enabled, so establish its documented drain prerequisite
	// before exercising the older migration 13 rollback.
	if result := db.Model(&models.ChainAssetState{}).
		Where("chain_asset_id = ?", evm.AssetID).
		Update("withdraw_enabled", false); result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("disable EVM withdrawals before guarded rollback: rows=%d err=%v", result.RowsAffected, result.Error)
	}
	testutil.ApplyDownMigrationsFrom(t, db, 13)
	assertSweepCapability(t, db, evm.AssetID, false)
	assertSweepCapability(t, db, otherNamespace.AssetID, true)
	assertSweepCapability(t, db, unbound.AssetID, true)
}

func seedSweepRuntimeIdentity(
	t *testing.T,
	db *gorm.DB,
	blockchainID uuid.UUID,
	namespace, reference string,
) {
	t.Helper()
	now := time.Now().UTC()
	identity := models.ChainRuntimeIdentity{
		BlockchainID: blockchainID,
		Namespace:    namespace, Reference: reference,
		ActivatedAt: now, CreatedBy: "sweep-containment-test",
		ChangeReason: "migration containment fixture", CreatedAt: now,
	}
	if err := db.Omit(clause.Associations).Create(&identity).Error; err != nil {
		t.Fatalf("seed %s:%s runtime identity: %v", namespace, reference, err)
	}
}

func assertSweepCapability(t *testing.T, db *gorm.DB, assetID uuid.UUID, want bool) {
	t.Helper()
	var state models.ChainAssetState
	if err := db.First(&state, "chain_asset_id = ?", assetID).Error; err != nil {
		t.Fatalf("load asset state %s: %v", assetID, err)
	}
	if state.SweepEnabled != want {
		t.Fatalf("asset %s sweep_enabled = %t, want %t", assetID, state.SweepEnabled, want)
	}
}
