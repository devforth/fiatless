// Package sqlfrag holds SQL fragments several queries embed verbatim; each names the alias it expects.
package sqlfrag

// Must stay in step with the enforce_healthy_canonical_checkpoint_for_reservation trigger.
// The weaker gates in evmsweep and solanaoutbound differ on purpose.
const HealthyCheckpoint = `checkpoint.version > 0
	AND checkpoint.next_position > 0
	AND checkpoint.last_block_id IS NOT NULL
	AND checkpoint.last_block_hash IS NOT NULL
	AND btrim(checkpoint.last_block_hash) <> ''
	AND checkpoint.node_heads_observed_at IS NOT NULL
	AND checkpoint.last_successful_scan_at IS NOT NULL
	AND checkpoint.scanner_stale IS FALSE
	AND checkpoint.scanner_lag = 0
	AND checkpoint.halted_at IS NULL
	AND checkpoint.halt_reason IS NULL
	AND checkpoint.last_error IS NULL`

// customer_payments' rule for a credit in asset, verbatim: one of the network's wallets signed it, pays in it with no
// signer (Bitcoin), or ends its live (non-orphaned) events with less of asset. eip155's lower() arms use
// idx_wallets_lower_address.
func SentByOwnWallet(transaction, asset string) string {
	return `(` + ownWallet(transaction, transaction+`.sender_address`) + `
		OR (` + transaction + `.sender_address IS NULL AND EXISTS (
			SELECT 1 FROM chain_events AS spent_event
			  JOIN chain_effects AS spent
			    ON spent.event_id = spent_event.id AND spent.blockchain_id = spent_event.blockchain_id
			 WHERE spent_event.chain_transaction_id = ` + transaction + `.id AND spent.amount < 0
			   AND ` + ownWallet(transaction, `spent.address`) + `))
		OR EXISTS (
			SELECT 1 FROM chain_events AS spent_event
			  JOIN chain_effects AS spent
			    ON spent.event_id = spent_event.id AND spent.blockchain_id = spent_event.blockchain_id
			 WHERE spent_event.chain_transaction_id = ` + transaction + `.id AND spent.chain_asset_id = ` + asset + `
			   AND spent_event.status <> 'orphaned'
			   AND ` + ownWallet(transaction, `spent.address`) + `
			 GROUP BY spent.address
			HAVING sum(spent.amount) < 0))`
}

func ownWallet(transaction, address string) string {
	return `(EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = ` + transaction + `.blockchain_id
			   AND own.address = ` + address + `)
		OR (EXISTS (
			SELECT 1 FROM chain_runtime_identities AS runtime
			 WHERE runtime.blockchain_id = ` + transaction + `.blockchain_id AND runtime.namespace = 'eip155')
		AND EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = ` + transaction + `.blockchain_id
			   AND lower(own.address) = lower(` + address + `))))`
}

// nowExpr stays a parameter: CURRENT_TIMESTAMP and clock_timestamp() differ inside a transaction.
func LatestActivatedAllowlistRevision(blockchainExpr, nowExpr string) string {
	return `(
		SELECT revision.revision
		  FROM asset_allowlist_revisions AS revision
		 WHERE revision.blockchain_id = ` + blockchainExpr + `
		   AND revision.activated_at <= ` + nowExpr + `
		 ORDER BY revision.revision DESC
		 LIMIT 1
	)`
}
