package outbound

// TakenByReorg reads, as alias, the withdrawals whose transaction a reorg took, from the few reverted transactions the
// network condition names. Each step is by key alone (OFFSET 0): stale statistics start from every settled withdrawal.
func TakenByReorg(network, alias string) string {
	return `(SELECT id FROM chain_transactions AS taken WHERE ` + network + ` AND state = 'reverted' OFFSET 0) AS reverted
	 CROSS JOIN LATERAL (
	       SELECT * FROM withdrawals WHERE chain_transaction_id = reverted.id OFFSET 0) AS ` + alias
}

// OnChain says the network's transaction of this hash (both SQL expressions) is on chain. It is the first at or after
// its unique key: on stale statistics a plain probe reads the network's every transaction.
func OnChain(network, hash string) string {
	return `EXISTS (
	     SELECT 1 FROM (
	            SELECT blockchain_id, tx_hash, state FROM chain_transactions AS nearest
	             WHERE (blockchain_id, tx_hash) >= (` + network + `, ` + hash + `)
	             ORDER BY blockchain_id, tx_hash LIMIT 1) AS landed
	      WHERE landed.blockchain_id = ` + network + ` AND landed.tx_hash = ` + hash + ` AND landed.state <> 'reverted')`
}

// OffChain says a settled withdrawal (alias) left the chain with a reorg: its books stay, the transaction it settled on
// is reverted, and nothing it signed is on chain. It ends by itself once one of its transactions lands again.
func OffChain(withdrawal string) string {
	return `(` + withdrawal + `.status IN ('confirmed', 'failed') AND EXISTS (
	     SELECT 1 FROM chain_transactions AS settled_on
	      WHERE settled_on.id = ` + withdrawal + `.chain_transaction_id AND settled_on.state = 'reverted' OFFSET 0)
	 AND NOT EXISTS (
	     SELECT 1 FROM (
	            SELECT blockchain_id, tx_hash FROM signed_transaction_intents
	             WHERE withdrawal_id = ` + withdrawal + `.id OFFSET 0) AS own
	      WHERE ` + OnChain("own.blockchain_id", "own.tx_hash") + `))`
}

// MoveMayLandAgain says an internal move (alias) is off chain and its family has no proof that its bytes are dead: the
// address it moves waits.
func MoveMayLandAgain(move string) string {
	return `(` + OffChain(move) + `
	 AND NOT public.tron_signed_send_is_provably_absent(` + move + `.id, ` + move + `.blockchain_id)
	 AND NOT public.solana_signed_send_is_provably_absent(` + move + `.id, ` + move + `.blockchain_id)
	 AND NOT public.xrpl_signed_send_is_provably_absent(` + move + `.id, ` + move + `.blockchain_id))`
}

// PayoutOffChain says a confirmed payout that charged the asset (both SQL expressions) is off chain: the treasury holds
// its money again until it lands, and no Count or gap credit may book that as new.
func PayoutOffChain(network, asset string) string {
	return `EXISTS (
	     SELECT 1 FROM ` + TakenByReorg("blockchain_id = "+network, "payout") + `
	      WHERE payout.kind = 'payout' AND payout.status = 'confirmed' AND ` + asset + ` IN (
	            SELECT chain_asset_id FROM ledger_postings WHERE withdrawal_id = payout.id OFFSET 0)
	        AND ` + OffChain("payout") + `)`
}
