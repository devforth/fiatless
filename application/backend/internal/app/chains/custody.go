package chains

import (
	"fmt"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/models"
)

// localSignerProfile names the custody system that holds the keys: an
// in-process mnemonic. It is recorded in chain_signer_bindings and compared on
// every startup, so a move to a KMS is detected rather than accepted as "same
// address". The schema enforces ^[a-z][a-z0-9._-]{0,99}$.
const localSignerProfile = "local"

// assertSweepableAssets refuses a consolidation lane that could never select a
// row: every sweep claim query requires sweep_enabled on an active asset, and
// without one the lane runs its schedule, selects nothing and reports success.
func assertSweepableAssets(
	db *gorm.DB, blockchainID uuid.UUID, chain, setting string,
) error {
	var sweepable int64
	if err := db.Model(&models.ChainAssetState{}).
		Where("blockchain_id = ? AND state = ? AND sweep_enabled",
			blockchainID, models.ChainAssetStateActive).
		Count(&sweepable).Error; err != nil {
		return fmt.Errorf("count sweepable %s assets: %w", chain, err)
	}
	if sweepable == 0 {
		return fmt.Errorf(
			"%s sweeping is enabled but no active asset on %s has sweep_enabled, so the "+
				"lane would consolidate nothing and report success. Provisioning sets this "+
				"from %s; an asset quarantined after provisioning also lands here",
			chain, blockchainID, setting)
	}
	return nil
}

// refuseUnpolicedSweepAssets is the converse of assertSweepableAssets: every
// sweepable asset must be one this process can plan. A sweep claim resolves its
// policy by {namespace, reference, asset_key}; an asset with no entry is
// skipped in silence while sweep_enabled advertises consolidation for it.
// `fiatless enable-asset -sweep` opens the gate without consulting any policy.
func refuseUnpolicedSweepAssets(
	db *gorm.DB, blockchainID uuid.UUID, chain, setting string, assetKeys []string,
) error {
	// An empty list must refuse: `NOT IN ()` matches nothing, so a nil slice
	// would clear every asset and turn this guard into decoration.
	if len(assetKeys) == 0 {
		return fmt.Errorf(
			"refusing to check %s sweep admissions on %s against an empty policy set; "+
				"%s names no asset for this network",
			chain, blockchainID, setting)
	}
	var unpoliced []struct {
		AssetKey string `gorm:"column:asset_key"`
	}
	if err := db.Raw(`
		SELECT asset.asset_key
		  FROM chain_assets AS asset
		  JOIN chain_asset_states AS asset_state
		    ON asset_state.chain_asset_id = asset.id
		   AND asset_state.blockchain_id = asset.blockchain_id
		 WHERE asset.blockchain_id = ?
		   AND asset_state.state = 'active'
		   AND asset_state.sweep_enabled
		   AND asset.asset_key NOT IN ?
		 ORDER BY asset.asset_key
	`, blockchainID, assetKeys).Scan(&unpoliced).Error; err != nil {
		return fmt.Errorf("list unpoliced %s sweep assets on %s: %w", chain, blockchainID, err)
	}
	if len(unpoliced) == 0 {
		return nil
	}
	return fmt.Errorf(
		"asset %q on %s has sweep_enabled but %s does not name it, so the sweep "+
			"planner can never select it while the merchant API advertises "+
			"consolidation for it. Either add it to %s, or withdraw the gate:\n"+
			"  fiatless enable-asset -chain %s -asset <chain_asset_id> \\\n"+
			"    -operator <name> -verified-by <how> -reason <why>",
		unpoliced[0].AssetKey, blockchainID, setting, setting, blockchainID)
}
