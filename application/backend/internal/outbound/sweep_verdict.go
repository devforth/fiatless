package outbound

import (
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The wallet's latest verdict on asset, one row a pair: it says why nothing is swept until the planner looks again. A
// lane writes it with the fail of the sweep it ends, or the planner would queue that sweep again at once.
func RecordSweepVerdict(tx *gorm.DB, depositWalletID, chainAssetID uuid.UUID, verdict string) error {
	return tx.Exec(`
		INSERT INTO sweep_verdicts AS verdict (deposit_wallet_id, chain_asset_id, verdict, decided_at)
		VALUES (?, ?, ?, clock_timestamp())
		ON CONFLICT (deposit_wallet_id, chain_asset_id) DO UPDATE
		   SET verdict = EXCLUDED.verdict, decided_at = EXCLUDED.decided_at
	`, depositWalletID, chainAssetID, verdict).Error
}
