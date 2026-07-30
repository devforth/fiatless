package chains

import (
	"fmt"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/models"
)

// localSignerProfile names the custody system that holds the keys.
//
// "local" means an in-process mnemonic: the signing key is derived at startup
// and lives in this process's memory. It is recorded in chain_signer_bindings so
// a later audit can tell WHICH custody model produced a treasury address, not
// just what the address was.
//
// That distinction matters because the profile is compared on every startup. A
// deployment that moves to a KMS keeps the same derived address only by
// coincidence; recording the profile means the move is detected rather than
// silently accepted as "same address, must be fine".
//
// It must match ^[a-z][a-z0-9._-]{0,99}$ — the schema enforces it.
const localSignerProfile = "local"

// assertSweepableAssets refuses a consolidation lane that could never select a
// row, so a misconfiguration is a startup failure instead of silence.
//
// Every sweep claim query requires chain_asset_states.sweep_enabled on an active
// asset. With none, the lane acquires its lease, runs its full schedule, selects
// nothing and reports success forever — indistinguishable from a lane with
// nothing to do. That is the failure mode this whole guard exists for.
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

// refuseUnpolicedSweepAssets is the CONVERSE of assertSweepableAssets, and the
// two catch opposite halves of the same misconfiguration.
//
// assertSweepableAssets asks "is there at least ONE asset to sweep" — it catches
// a lane composed over nothing. This asks "is EVERY sweepable asset one this
// process can actually plan" — it catches a capability the lane does not have.
//
// The second is the one that reaches a customer. A sweep claim resolves its
// policy by {namespace, reference, asset_key}; an asset with no entry returns
// ErrPolicyUnavailable and is skipped in silence, forever. Meanwhile
// chain_asset_states.sweep_enabled is true, so the merchant API advertises
// consolidation for it. Nothing fails, nothing logs, and the forward guard above
// stays satisfied by whichever OTHER asset does have a policy.
//
// It ran on EVM only. Tron, Solana and XRPL parse per-asset policies with the
// same strict parser into the same map and had no equivalent, so on those chains
// the disagreement was permanent rather than lasting until the next restart.
//
// An operator reaches this state through a documented command: admission leaves
// a token at sweep_enabled = false, and `fiatless enable-asset -sweep` turns it
// on without consulting any policy.
func refuseUnpolicedSweepAssets(
	db *gorm.DB, blockchainID uuid.UUID, chain, setting string, assetKeys []string,
) error {
	// An empty list must refuse rather than pass. `NOT IN ()` matches nothing, so
	// a nil slice would clear every asset and turn this guard into decoration —
	// which is exactly the failure mode it exists to prevent.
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
