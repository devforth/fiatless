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
	     CROSS JOIN LATERAL (
	            SELECT wallet.id, wallet.meta_id FROM wallets AS wallet WHERE wallet.address = paid.address
	            OFFSET 0) AS wallet
	     CROSS JOIN LATERAL (
	            SELECT meta.blockchain_id FROM wallet_meta AS meta WHERE meta.id = wallet.meta_id
	            OFFSET 0) AS meta
	     WHERE meta.blockchain_id = paid.blockchain_id
	    UNION
	    SELECT paid.blockchain_id, paid.chain_asset_id, wallet.id
	      FROM paid
	     CROSS JOIN LATERAL (
	            SELECT wallet.id, wallet.meta_id FROM wallets AS wallet WHERE lower(wallet.address) = paid.address
	            OFFSET 0) AS wallet
	     CROSS JOIN LATERAL (
	            SELECT meta.blockchain_id FROM wallet_meta AS meta WHERE meta.id = wallet.meta_id
	            OFFSET 0) AS meta
	     WHERE meta.blockchain_id = paid.blockchain_id
	       AND EXISTS (SELECT 1 FROM chain_runtime_identities AS runtime
	                    WHERE runtime.blockchain_id = paid.blockchain_id AND runtime.namespace = 'eip155'))
	SELECT DISTINCT deposit.id AS deposit_wallet_id, holder.chain_asset_id
	  FROM holder
	 CROSS JOIN LATERAL (
	        SELECT deposit.id, deposit.blockchain_id, deposit.status FROM deposit_wallets AS deposit
	         WHERE deposit.wallet_id = holder.wallet_id
	        OFFSET 0) AS deposit
	 CROSS JOIN LATERAL (
	        SELECT asset.blockchain_id, asset.state FROM chain_assets AS asset WHERE asset.id = holder.chain_asset_id
	        OFFSET 0) AS asset
	 WHERE deposit.blockchain_id = holder.blockchain_id AND deposit.status = 'active'
	   AND asset.blockchain_id = holder.blockchain_id AND asset.state = 'active'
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
