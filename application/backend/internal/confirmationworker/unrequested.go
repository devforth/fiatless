package confirmationworker

import (
	"fmt"

	"fiatless/internal/depositrecon"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The customer addresses and active assets the transaction pays without naming a wallet, in lock order. Addresses are
// matched once each, not once per transfer.
const unrequestedPairsSQL = `
	WITH paid AS MATERIALIZED (
	    SELECT DISTINCT effect.blockchain_id, effect.address, effect.chain_asset_id
	      FROM chain_events AS event
	      JOIN chain_effects AS effect ON effect.event_id = event.id AND effect.blockchain_id = event.blockchain_id
	     WHERE event.chain_transaction_id = ?
	       AND effect.wallet_id IS NULL AND effect.kind = 'balance_delta' AND effect.amount > 0)
	SELECT DISTINCT deposit.id AS deposit_wallet_id, paid.chain_asset_id
	  FROM paid
	  JOIN chain_runtime_identities AS runtime ON runtime.blockchain_id = paid.blockchain_id
	  JOIN wallet_meta AS meta ON meta.blockchain_id = paid.blockchain_id
	  JOIN wallets AS wallet
	    ON wallet.meta_id = meta.id
	   AND (wallet.address = paid.address OR (runtime.namespace = 'eip155' AND lower(wallet.address) = paid.address))
	  JOIN deposit_wallets AS deposit
	    ON deposit.wallet_id = wallet.id AND deposit.blockchain_id = paid.blockchain_id AND deposit.status = 'active'
	  JOIN chain_asset_states AS state
	    ON state.chain_asset_id = paid.chain_asset_id AND state.blockchain_id = paid.blockchain_id
	   AND state.state = 'active'
	 ORDER BY 1, 2`

// Raises, follows or resolves the incident of each customer address and asset the transaction paid unrequested.
func followUnrequestedArrivals(tx *gorm.DB, transactionID uuid.UUID) error {
	var pairs []struct {
		DepositWalletID uuid.UUID `gorm:"column:deposit_wallet_id"`
		ChainAssetID    uuid.UUID `gorm:"column:chain_asset_id"`
	}
	if err := tx.Raw(unrequestedPairsSQL, transactionID).Scan(&pairs).Error; err != nil {
		return fmt.Errorf("find the transaction's unrequested arrivals: %w", err)
	}
	for _, pair := range pairs {
		if err := depositrecon.FollowArrivals(tx, pair.DepositWalletID, pair.ChainAssetID); err != nil {
			return err
		}
	}
	return nil
}
