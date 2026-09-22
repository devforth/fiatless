package chains

import (
	"fmt"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// localSignerProfile names the custody system that holds the keys: an
// in-process mnemonic. It is recorded in chain_signer_bindings and compared on
// every startup, so a move to a KMS is detected rather than accepted as "same
// address". The schema enforces ^[a-z][a-z0-9._-]{0,99}$.
const localSignerProfile = "local"

// refuseUnpolicedSweepAssets refuses an asset that carries the sweep
// capability without a policy: the planner would never select it.
func refuseUnpolicedSweepAssets(db *gorm.DB, blockchainID uuid.UUID, chain string) error {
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
		   AND NOT EXISTS (
		       SELECT 1 FROM chain_sweep_policies AS policy
		        WHERE policy.chain_asset_id = asset_state.chain_asset_id
		          AND policy.blockchain_id = asset_state.blockchain_id)
		 ORDER BY asset.asset_key
	`, blockchainID).Scan(&unpoliced).Error; err != nil {
		return fmt.Errorf("list unpoliced %s sweep assets on %s: %w", chain, blockchainID, err)
	}
	if len(unpoliced) == 0 {
		return nil
	}
	return fmt.Errorf(
		"asset %q on %s carries the sweep capability but has no sweep policy, so the "+
			"planner can never select it while the merchant API advertises consolidation "+
			"for it. Enter a sweep policy for it from the operator console, which grants "+
			"the capability and the threshold together, or withdraw the capability:\n"+
			"  fiatless enable-asset -chain %s -asset <chain_asset_id> \\\n"+
			"    -operator <name> -verified-by <how> -reason <why>",
		unpoliced[0].AssetKey, chain, blockchainID)
}
