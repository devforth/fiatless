package repositories_test

import (
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/testutil"
)

// A policy requires the sweep capability, and the capability cannot be
// withdrawn while a policy names the asset.
func TestASweepPolicyAndTheSweepCapabilityCannotDisagree(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)

	insertPolicy := func(handle *gorm.DB, assetID uuid.UUID) error {
		return handle.Exec(`
			INSERT INTO chain_sweep_policies (
				chain_asset_id, blockchain_id, minimum_sweep_amount, retain_amount,
				created_by, change_reason
			) VALUES (?, ?, '1', '0', 'guard-test', 'covering the fence')`,
			assetID, fixture.BlockchainID).Error
	}
	setCapability := func(handle *gorm.DB, assetID uuid.UUID, sweep bool) error {
		return handle.Exec(`
			UPDATE chain_asset_states SET sweep_enabled = ?, updated_at = clock_timestamp()
			 WHERE chain_asset_id = ?`, sweep, assetID).Error
	}
	policyCount := func(assetID uuid.UUID) int64 {
		var n int64
		if err := db.Raw(`SELECT count(*) FROM chain_sweep_policies WHERE chain_asset_id = ?`,
			assetID).Scan(&n).Error; err != nil {
			t.Fatalf("count policies: %v", err)
		}
		return n
	}

	// An active asset without the capability, as a freshly listed token is.
	testutil.RequireRefusal(t, insertPolicy(db, fixture.NativeAssetID),
		"23514", "sweep capability",
		"policy an asset that carries no sweep capability")

	// Positive control: the same insert with the capability granted succeeds.
	if err := setCapability(db, fixture.NativeAssetID, true); err != nil {
		t.Fatalf("grant the sweep capability: %v", err)
	}
	if err := insertPolicy(db, fixture.NativeAssetID); err != nil {
		t.Fatalf("the same policy was refused on a sweepable asset: %v", err)
	}

	// The capability cannot be withdrawn under a live policy...
	testutil.RequireRefusal(t, setCapability(db, fixture.NativeAssetID, false),
		"23514", "cannot be withdrawn while a sweep policy",
		"withdraw the sweep capability under a live policy")

	// ...and the way through is the one the door takes: both in one transaction.
	if err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`DELETE FROM chain_sweep_policies WHERE chain_asset_id = ?`,
			fixture.NativeAssetID).Error; err != nil {
			return err
		}
		return setCapability(tx, fixture.NativeAssetID, false)
	}); err != nil {
		t.Fatalf("removing the policy and the capability together was refused: %v", err)
	}
	if got := policyCount(fixture.NativeAssetID); got != 0 {
		t.Fatalf("policies after the paired removal = %d, want 0", got)
	}
}

// TestQuarantineTakesTheSweepPolicyWithIt: quarantine forces the capability off,
// so the guard must allow it and drop the policy rather than block the quarantine.
func TestQuarantineTakesTheSweepPolicyWithIt(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)

	if err := db.Exec(`
		UPDATE chain_asset_states SET sweep_enabled = true, updated_at = clock_timestamp()
		 WHERE chain_asset_id = ?`, fixture.TokenAssetID).Error; err != nil {
		t.Fatalf("grant the sweep capability: %v", err)
	}
	if err := db.Exec(`
		INSERT INTO chain_sweep_policies (
			chain_asset_id, blockchain_id, minimum_sweep_amount, retain_amount,
			created_by, change_reason
		) VALUES (?, ?, '25', '0', 'guard-test', 'covering the quarantine path')`,
		fixture.TokenAssetID, fixture.BlockchainID).Error; err != nil {
		t.Fatalf("seed the policy: %v", err)
	}

	// The emergency action, exactly as an operator issues it: the state moves
	// and the capabilities go with it, because the CHECK requires that.
	if err := db.Exec(`
		UPDATE chain_asset_states
		   SET state = 'quarantined', reason_code = 'contract_reported_malicious',
		       deposit_enabled = false, withdraw_enabled = false,
		       sweep_enabled = false, updated_at = clock_timestamp()
		 WHERE chain_asset_id = ?`, fixture.TokenAssetID).Error; err != nil {
		t.Fatalf("quarantine was refused: %v. A fence that blocks quarantine is "+
			"worse than the one it protects against", err)
	}

	var remaining int64
	if err := db.Raw(`SELECT count(*) FROM chain_sweep_policies WHERE chain_asset_id = ?`,
		fixture.TokenAssetID).Scan(&remaining).Error; err != nil {
		t.Fatalf("count policies: %v", err)
	}
	if remaining != 0 {
		t.Fatalf("policies surviving a quarantine = %d, want 0: the asset cannot be "+
			"swept while quarantined, so a surviving row would resume on re-listing",
			remaining)
	}

	// No policy can be written back while the asset stays quarantined.
	testutil.RequireRefusal(t, db.Exec(`
		INSERT INTO chain_sweep_policies (
			chain_asset_id, blockchain_id, minimum_sweep_amount, retain_amount,
			created_by, change_reason
		) VALUES (?, ?, '25', '0', 'guard-test', 'should not be admitted')`,
		fixture.TokenAssetID, fixture.BlockchainID).Error,
		"23514", "requires an active asset",
		"policy a quarantined asset")
}
