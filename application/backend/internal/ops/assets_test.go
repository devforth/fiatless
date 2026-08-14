package ops

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/models"
)

// tronNetwork seeds a provisioned Tron network with an ingested checkpoint, so
// an asset has something real to be verified against.
func tronNetwork(t *testing.T, db *gorm.DB) (blockchainID uuid.UUID, coinCode string) {
	t.Helper()
	checkpointID, blockchainID := haltedCheckpoint(t, db)
	// haltedCheckpoint seeds a halt on purpose; activation must see a running
	// chain, so clear it the way an operator would.
	if _, err := ClearHalt(context.Background(), db, ClearHaltRequest{
		CheckpointID: checkpointID, Operator: "fixture", Reason: "fixture needs a running chain",
	}); err != nil {
		t.Fatalf("clear fixture halt: %v", err)
	}
	var code string
	if err := db.Raw(`
		SELECT c.code FROM coins c
		  JOIN chains ch ON ch.native_coin_id = c.id
		  JOIN blockchains b ON b.chain_id = ch.id
		 WHERE b.id = ?`, blockchainID).Scan(&code).Error; err != nil {
		t.Fatal(err)
	}
	return blockchainID, code
}

func nativeAssetID(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) uuid.UUID {
	t.Helper()
	var found struct {
		ID uuid.UUID `gorm:"column:id"`
	}
	if err := db.Raw(`
		SELECT id FROM chain_assets WHERE blockchain_id = ? AND standard = 'native'
	`, blockchainID).Scan(&found).Error; err != nil {
		t.Fatal(err)
	}
	return found.ID
}

const usdtNile = "TXLAQ63Xg1NAzckPwKHvzw7CSEmLMEqcdj"

func TestAdmitAndEnableMakesATokenUsable(t *testing.T) {
	db := testutilDB(t)
	blockchainID, coinCode := tronNetwork(t, db)
	ctx := context.Background()

	admitted, err := AdmitAsset(ctx, db, AdmitAssetRequest{
		BlockchainID: blockchainID, Standard: models.AssetStandardTronTRC20,
		Contract: usdtNile, Decimals: 6, Coin: coinCode,
		Operator: "listing@example.com", Reason: "merchant requested USDT",
	})
	if err != nil {
		t.Fatalf("admit: %v", err)
	}
	if admitted.Revision != 2 || admitted.AssetCount != 2 {
		t.Fatalf("admission should publish revision 2 carrying native + token, got revision %d with %d assets",
			admitted.Revision, admitted.AssetCount)
	}

	// Admitted means decodable, NOT spendable. This is the property that makes
	// listing a token safe to do without a deploy.
	var inert int64
	if err := db.Raw(`
		SELECT count(*) FROM chain_asset_states
		 WHERE chain_asset_id = ? AND state = 'pending_validation'
		   AND NOT deposit_enabled AND NOT withdraw_enabled AND NOT sweep_enabled
	`, admitted.ChainAssetID).Scan(&inert).Error; err != nil {
		t.Fatal(err)
	}
	if inert != 1 {
		t.Fatal("a newly admitted asset must be inert")
	}

	enabled, err := EnableAsset(ctx, db, EnableAssetRequest{
		BlockchainID: blockchainID, ChainAssetID: admitted.ChainAssetID,
		Deposit: true, Withdraw: true,
		Operator: "listing@example.com", Reason: "verified against Tronscan",
		VerificationSource: "tronscan+issuer",
	})
	if err != nil {
		t.Fatalf("enable: %v", err)
	}

	var active int64
	if err := db.Raw(`
		SELECT count(*) FROM chain_asset_states
		 WHERE chain_asset_id = ? AND state = 'active' AND reason_code IS NULL
		   AND deposit_enabled AND withdraw_enabled AND NOT sweep_enabled
		   AND verified_position = ?
		   AND verification->>'source' = 'tronscan+issuer'
	`, admitted.ChainAssetID, enabled.VerifiedPosition).Scan(&active).Error; err != nil {
		t.Fatal(err)
	}
	if active != 1 {
		t.Fatal("the asset did not reach active with its capabilities and verification point")
	}

	// Both operator actions must be on the record.
	var audits int64
	if err := db.Raw(`
		SELECT count(*) FROM audit_events
		 WHERE target_id = ? AND action IN ('chain_asset.admit', 'chain_asset.enable')
		   AND actor_id = 'listing@example.com'
	`, admitted.ChainAssetID.String()).Scan(&audits).Error; err != nil {
		t.Fatal(err)
	}
	if audits != 2 {
		t.Fatalf("expected an audit row per action, got %d", audits)
	}
}

func TestEnableRefusesAnAssetNobodyAdmitted(t *testing.T) {
	db := testutilDB(t)
	blockchainID, _ := tronNetwork(t, db)

	_, err := EnableAsset(context.Background(), db, EnableAssetRequest{
		BlockchainID: blockchainID, ChainAssetID: uuid.New(),
		Deposit: true, Operator: "listing@example.com",
		Reason: "wishful", VerificationSource: "none",
	})
	if !errors.Is(err, ErrAssetNotAdmitted) {
		t.Fatalf("activating an unknown asset must refuse, got %v", err)
	}
}

func TestEnableRefusesWithoutAVerifiableChain(t *testing.T) {
	db := testutilDB(t)
	blockchainID, coinCode := tronNetwork(t, db)
	ctx := context.Background()

	admitted, err := AdmitAsset(ctx, db, AdmitAssetRequest{
		BlockchainID: blockchainID, Standard: models.AssetStandardTronTRC20,
		Contract: usdtNile, Decimals: 6, Coin: coinCode,
		Operator: "listing@example.com", Reason: "merchant requested USDT",
	})
	if err != nil {
		t.Fatalf("admit: %v", err)
	}
	// A halted chain cannot answer "verified at which position?".
	if err := db.Exec(`
		UPDATE chain_sync_checkpoints
		   SET halted_at = clock_timestamp(), halt_reason = 'test halt'
		 WHERE blockchain_id = ?`, blockchainID).Error; err != nil {
		t.Fatal(err)
	}

	_, err = EnableAsset(ctx, db, EnableAssetRequest{
		BlockchainID: blockchainID, ChainAssetID: admitted.ChainAssetID,
		Deposit: true, Operator: "listing@example.com",
		Reason: "in a hurry", VerificationSource: "tronscan",
	})
	if !errors.Is(err, ErrCheckpointUnusable) {
		t.Fatalf("activation against a halted chain must refuse, got %v", err)
	}
}

// TestAdmitRefusesAnUnsupportedStandard.
//
// This test used to stand xrpl_issued up as the unsupported one. It is supported
// now, so the guard moved to a standard that genuinely has no admission arm:
// TRC-10 is a real Tron asset class this deployment cannot decode, and admitting
// one would publish an immutable revision the runtime refuses to load. Naming a
// standard that has since been implemented is how a refusal test quietly stops
// testing a refusal.
func TestAdmitRefusesAnUnsupportedStandard(t *testing.T) {
	db := testutilDB(t)
	blockchainID, coinCode := tronNetwork(t, db)

	_, err := AdmitAsset(context.Background(), db, AdmitAssetRequest{
		BlockchainID: blockchainID, Standard: models.AssetStandardTronTRC10,
		Contract: usdtNile, Decimals: 6, Coin: coinCode,
		Operator: "listing@example.com", Reason: "TRC-10",
	})
	if err == nil || !strings.Contains(err.Error(), "unsupported asset standard") {
		t.Fatalf("an unsupported standard must be refused by name, got %v", err)
	}
}

// TestUpgradePinnedNativeAssetIsRepaired covers the upgrade-in-place hazard:
// the pre-v1 stream at tag `legacy-migration-baseline-v0` backfilled every
// pre-existing asset as pending_validation, and nothing ever repaired the
// native one — so an upgraded deployment could not take a deposit in the
// chain's own currency, while a fresh install could. No migration in this
// directory backfills, so the state below has to be staged by hand.
func TestUpgradePinnedNativeAssetIsRepaired(t *testing.T) {
	db := testutilDB(t)
	blockchainID, _ := tronNetwork(t, db)

	nativeID := nativeAssetID(t, db, blockchainID)
	// Reproduce exactly what that pre-v1 backfill leaves behind.
	if err := db.Exec(`
		UPDATE chain_asset_states
		   SET state = 'pending_validation', reason_code = 'awaiting_initial_validation',
		       deposit_enabled = false, withdraw_enabled = false, sweep_enabled = false
		 WHERE chain_asset_id = ?`, nativeID).Error; err != nil {
		t.Fatal(err)
	}

	// A restart re-runs provisioning; that is when the repair must happen.
	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: "tron", Reference: "0x2b6653dc",
		NativeDecimals: 6, RequiredConfirmations: 1,
		ProvisioningReason: "restart after upgrade", VerificationSource: "test",
	}}, "upgrade-repair-test"); err != nil {
		t.Fatalf("re-provision: %v", err)
	}

	var repaired int64
	if err := db.Raw(`
		SELECT count(*) FROM chain_asset_states
		 WHERE chain_asset_id = ? AND state = 'active' AND reason_code IS NULL
		   AND deposit_enabled AND withdraw_enabled
	`, nativeID).Scan(&repaired).Error; err != nil {
		t.Fatal(err)
	}
	if repaired != 1 {
		t.Fatal("an upgrade-pinned native asset was not repaired: the chain cannot take its own currency")
	}
}

// TestRepairLeavesADeliberatelyClosedAssetAlone is the other half: the repair
// must not become a way for a restart to undo an operator's decision.
func TestRepairLeavesADeliberatelyClosedAssetAlone(t *testing.T) {
	db := testutilDB(t)
	blockchainID, _ := tronNetwork(t, db)

	nativeID := nativeAssetID(t, db, blockchainID)
	if err := db.Exec(`
		UPDATE chain_asset_states
		   SET state = 'quarantined', reason_code = 'operator_closed',
		       deposit_enabled = false, withdraw_enabled = false, sweep_enabled = false
		 WHERE chain_asset_id = ?`, nativeID).Error; err != nil {
		t.Fatal(err)
	}

	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: "tron", Reference: "0x2b6653dc",
		NativeDecimals: 6, RequiredConfirmations: 1,
		ProvisioningReason: "restart", VerificationSource: "test",
	}}, "quarantine-respect-test"); err != nil {
		t.Fatalf("re-provision: %v", err)
	}

	var stillClosed int64
	if err := db.Raw(`
		SELECT count(*) FROM chain_asset_states
		 WHERE chain_asset_id = ? AND state = 'quarantined'
	`, nativeID).Scan(&stillClosed).Error; err != nil {
		t.Fatal(err)
	}
	if stillClosed != 1 {
		t.Fatal("a restart un-quarantined an asset an operator had closed")
	}
}
