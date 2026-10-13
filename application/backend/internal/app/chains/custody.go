package chains

import (
	"fmt"
	"maps"
	"slices"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Stored in chain_signer_bindings and compared at every startup: changing it is a custody change.
const localSignerProfile = "local"

// A network whose wallet seed phrase this process holds, and the setting that supplied it.
type HeldSeed struct{ Network, Setting string }

// From the configuration, so a chain left out still reports the seed its process holds.
func HeldSeeds(chain Chain) []HeldSeed {
	var held []HeldSeed
	add := func(mnemonic, network, setting string) {
		if mnemonic != "" {
			held = append(held, HeldSeed{Network: network, Setting: setting})
		}
	}
	switch c := chain.(type) {
	case *evmChain:
		add(c.cfg.EthereumMnemonic, "Ethereum", "ETHEREUM_WALLET_MNEMONIC")
		add(c.cfg.BSCMnemonic, "BSC", "BSC_WALLET_MNEMONIC")
		// Only composed dynamic networks are known here; each resolved its signer profile's seed.
		for _, chainID := range slices.Sorted(maps.Keys(c.dynamicRuntime)) {
			held = append(held, HeldSeed{
				Network: fmt.Sprintf("eip155:%d", chainID), Setting: "EVM_DYNAMIC_SIGNER_PROFILES_JSON"})
		}
	case *tronChain:
		add(c.cfg.Mnemonic, "Tron", "TRON_WALLET_MNEMONIC")
	case *solanaChain:
		add(c.cfg.Mnemonic, "Solana", "SOLANA_WALLET_MNEMONIC")
	case *xrplChain:
		add(c.cfg.Mnemonic, "XRPL", "XRPL_WALLET_MNEMONIC")
	case *bitcoinChain:
		add(c.cfg.Mnemonic, "Bitcoin", "BITCOIN_WALLET_MNEMONIC")
	}
	return held
}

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
