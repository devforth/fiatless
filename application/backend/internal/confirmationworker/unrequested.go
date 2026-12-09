package confirmationworker

import (
	"fmt"

	"github.com/devforth/fiatless/application/backend/internal/depositrecon"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The customer addresses and active assets the transaction pays without naming a wallet, in lock order: its events,
// then their effects by key; each address once, each spelling through its own index.
const unrequestedPairsSQL = `
	WITH event AS MATERIALIZED (
	    SELECT event.id, event.blockchain_id FROM chain_events AS event WHERE event.chain_transaction_id = ?
	), paid AS MATERIALIZED (
	    SELECT DISTINCT effect.blockchain_id, effect.address, effect.chain_asset_id
	      FROM event
	     CROSS JOIN LATERAL (
	            SELECT effect.blockchain_id, effect.address, effect.chain_asset_id, effect.wallet_id, effect.kind,
	                   effect.amount
	              FROM chain_effects AS effect WHERE effect.event_id = event.id
	            OFFSET 0) AS effect
	     WHERE effect.blockchain_id = event.blockchain_id
	       AND effect.wallet_id IS NULL AND effect.kind = 'balance_delta' AND effect.amount > 0
	), holder AS (
	    SELECT paid.blockchain_id, paid.chain_asset_id, wallet.id AS wallet_id
	      FROM paid
	      JOIN chain_runtime_identities AS runtime ON runtime.blockchain_id = paid.blockchain_id
	      JOIN wallet_meta AS meta ON meta.blockchain_id = paid.blockchain_id
	      JOIN wallets AS wallet ON wallet.meta_id = meta.id AND wallet.address = paid.address
	    UNION
	    SELECT paid.blockchain_id, paid.chain_asset_id, wallet.id
	      FROM paid
	      JOIN chain_runtime_identities AS runtime
	        ON runtime.blockchain_id = paid.blockchain_id AND runtime.namespace = 'eip155'
	      JOIN wallet_meta AS meta ON meta.blockchain_id = paid.blockchain_id
	      JOIN wallets AS wallet ON wallet.meta_id = meta.id AND lower(wallet.address) = paid.address)
	SELECT DISTINCT deposit.id AS deposit_wallet_id, holder.chain_asset_id
	  FROM holder
	  JOIN deposit_wallets AS deposit
	    ON deposit.wallet_id = holder.wallet_id AND deposit.blockchain_id = holder.blockchain_id
	   AND deposit.status = 'active'
	  JOIN chain_assets AS asset
	    ON asset.id = holder.chain_asset_id AND asset.blockchain_id = holder.blockchain_id
	   AND asset.state = 'active'
	 ORDER BY 1, 2`

// Follows the incident of each customer address and asset the transaction paid unrequested, by its own share.
func followUnrequestedArrivals(tx *gorm.DB, transactionID uuid.UUID) error {
	var pairs []depositrecon.Pair
	if err := tx.Raw(unrequestedPairsSQL, transactionID).Scan(&pairs).Error; err != nil {
		return fmt.Errorf("find the transaction's unrequested arrivals: %w", err)
	}
	if len(pairs) == 0 {
		return nil
	}
	// First: unrequested_arrivals and the follow read it by key.
	if err := tx.Exec(sqlfrag.JudgeOwnSpends("payment.id = ?"), transactionID).Error; err != nil {
		return fmt.Errorf("store the transaction's own-spend verdicts: %w", err)
	}
	return depositrecon.FollowPayment(tx, transactionID, pairs...)
}
