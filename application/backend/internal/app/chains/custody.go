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

// tronHistorySyncAvailable records whether a Tron deposit wallet can reach
// history_sync_status = 'completed'.
//
// It cannot. internal/historybackfill ships an adapter for EVM only, and the
// Tron runtime registers no ActivationHookProvider, so its wallets are created
// 'pending' and nothing advances them. The Tron sweep lane selects only
// 'completed' wallets, so it can never claim one.
//
// This is a constant rather than a runtime probe because it is a property of
// what is COMPILED IN, not of the database. Flip it in the same change that
// adds internal/historybackfill/tron — and not before, or the lane goes back to
// running a full schedule over an empty selection.
const tronHistorySyncAvailable = false
