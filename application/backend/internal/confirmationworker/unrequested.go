package confirmationworker

import (
	"fmt"

	"fiatless/internal/depositrecon"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The customer addresses and active assets the transaction pays without naming a wallet, in lock order.
const unrequestedPairsSQL = `
	SELECT DISTINCT deposit.id AS deposit_wallet_id, effect.chain_asset_id
	  FROM chain_events AS event
	  JOIN chain_effects AS effect ON effect.event_id = event.id AND effect.blockchain_id = event.blockchain_id
	  JOIN chain_runtime_identities AS runtime ON runtime.blockchain_id = effect.blockchain_id
	  JOIN wallet_meta AS meta ON meta.blockchain_id = effect.blockchain_id
	  JOIN wallets AS wallet
	    ON wallet.meta_id = meta.id
	   AND (wallet.address = effect.address OR (runtime.namespace = 'eip155' AND lower(wallet.address) = effect.address))
	  JOIN deposit_wallets AS deposit
	    ON deposit.wallet_id = wallet.id AND deposit.blockchain_id = effect.blockchain_id AND deposit.status = 'active'
	  JOIN chain_asset_states AS state
	    ON state.chain_asset_id = effect.chain_asset_id AND state.blockchain_id = effect.blockchain_id
	   AND state.state = 'active'
	 WHERE event.chain_transaction_id = ?
	   AND effect.wallet_id IS NULL AND effect.kind = 'balance_delta' AND effect.amount > 0
	 ORDER BY 1, 2`

// The pair's open incident follows what is undecided there and resolves once nothing is, as when a reorg took it.
const followUnrequestedSQL = `
	WITH incident AS (SELECT deposit.id AS deposit_wallet_id, ?::uuid AS chain_asset_id, deposit.blockchain_id
	                    FROM deposit_wallets AS deposit WHERE deposit.id = ?),
	counted AS (
	    SELECT incident.*, counts.arrived - counts.dismissed AS undecided
	      FROM incident CROSS JOIN LATERAL (SELECT ` + depositrecon.ArrivalCounts + `) AS counts
	), resolved AS (
	    UPDATE unrequested_arrival_incidents AS incumbent
	       SET status = 'resolved', closed_at = clock_timestamp()
	      FROM counted
	     WHERE incumbent.deposit_wallet_id = counted.deposit_wallet_id
	       AND incumbent.chain_asset_id = counted.chain_asset_id AND incumbent.status = 'open' AND counted.undecided <= 0
	)
	INSERT INTO unrequested_arrival_incidents (blockchain_id, deposit_wallet_id, chain_asset_id, amount)
	SELECT blockchain_id, deposit_wallet_id, chain_asset_id, undecided FROM counted WHERE undecided > 0
	ON CONFLICT (deposit_wallet_id, chain_asset_id) WHERE status = 'open' DO UPDATE
	   SET amount = EXCLUDED.amount, last_seen_at = clock_timestamp()`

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
		// Counted under the lock, so a replica or the door cannot leave a stale count behind.
		if err := depositrecon.LockArrivals(tx, pair.DepositWalletID); err != nil {
			return err
		}
		if err := tx.Exec(followUnrequestedSQL, pair.ChainAssetID, pair.DepositWalletID).Error; err != nil {
			return fmt.Errorf("follow the unrequested arrival of wallet %s: %w", pair.DepositWalletID, err)
		}
	}
	return nil
}
