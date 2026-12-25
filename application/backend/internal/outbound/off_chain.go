package outbound

// TakenByReorg reads, as alias, the withdrawals whose transaction a reorg took, from the few reverted transactions the
// network condition names. Each step is by key alone (OFFSET 0): stale statistics start from every settled withdrawal.
func TakenByReorg(network, alias string) string {
	return `(SELECT id FROM chain_transactions AS taken WHERE ` + network + ` AND state = 'reverted' OFFSET 0) AS reverted
	 CROSS JOIN LATERAL (
	       SELECT * FROM withdrawals WHERE chain_transaction_id = reverted.id OFFSET 0) AS ` + alias
}

// UnconfirmedByReorg reads, as alias, the network's withdrawals whose transaction is not confirmed, each beside its
// unconfirmed.state: for a settled one a reorg took it, and it may have landed again since.
func UnconfirmedByReorg(network, alias string) string {
	return `(
	       SELECT id, state FROM chain_transactions AS taken
	        WHERE blockchain_id = ` + network + ` AND state IN ('detected', 'confirming')
	       UNION ALL
	       SELECT id, state FROM chain_transactions AS taken WHERE blockchain_id = ` + network + ` AND state = 'reverted'
	       OFFSET 0) AS unconfirmed -- two reads, each by its index: one of all three states read the whole network
	 CROSS JOIN LATERAL (
	       SELECT * FROM withdrawals WHERE chain_transaction_id = unconfirmed.id OFFSET 0) AS ` + alias
}

// OnChain says the network's transaction of this hash (both SQL expressions) is on chain. It is the first at or after
// its unique key: on stale statistics a plain probe reads the network's every transaction.
func OnChain(network, hash string) string { return transactionIs(network, hash, "<> 'reverted'") }

func transactionIs(network, hash, state string) string {
	return `EXISTS (
	     SELECT 1 FROM (
	            SELECT blockchain_id, tx_hash, state FROM chain_transactions AS nearest
	             WHERE (blockchain_id, tx_hash) >= (` + network + `, ` + hash + `)
	             ORDER BY blockchain_id, tx_hash LIMIT 1) AS landed
	      WHERE landed.blockchain_id = ` + network + ` AND landed.tx_hash = ` + hash + ` AND landed.state ` + state + `)`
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

// MayLandAgain says a settled withdrawal (alias) is off chain and nothing proves its bytes dead: no absence proof of its
// family, and on EVM no other transaction proven to hold its nonce.
func MayLandAgain(withdrawal string) string {
	return `(` + OffChain(withdrawal) + `
	 AND NOT public.tron_signed_send_is_provably_absent(` + withdrawal + `.id, ` + withdrawal + `.blockchain_id)
	 AND NOT public.solana_signed_send_is_provably_absent(` + withdrawal + `.id, ` + withdrawal + `.blockchain_id)
	 AND NOT public.xrpl_signed_send_is_provably_absent(` + withdrawal + `.id, ` + withdrawal + `.blockchain_id)
	 AND NOT EXISTS (
	     SELECT 1 FROM evm_nonce_allocations AS allocation
	      WHERE allocation.withdrawal_id = ` + withdrawal + `.id
	        AND public.evm_payout_nonce_consumed_elsewhere(` + withdrawal + `.blockchain_id, allocation.address,
	            allocation.nonce, ` + withdrawal + `.tx_hash)))`
}

// AnotherVersionLanded reads, as payout, the confirmed payout that signed the transaction of this id (an SQL
// expression) while the one it settled on left the chain with a reorg: only Bitcoin signs versions that replace each
// other. Read for every transaction that confirms, so each step is by key alone (OFFSET 0).
func AnotherVersionLanded(transaction string) string {
	return `(SELECT blockchain_id, tx_hash FROM chain_transactions WHERE id = ` + transaction + ` OFFSET 0) AS landed
	 CROSS JOIN LATERAL (
	       SELECT withdrawal_id, blockchain_id FROM signed_transaction_intents WHERE tx_hash = landed.tx_hash
	       OFFSET 0) AS version
	 CROSS JOIN LATERAL (
	       SELECT * FROM withdrawals WHERE id = version.withdrawal_id OFFSET 0) AS payout
	  JOIN chain_transactions AS settled_on
	    ON version.blockchain_id = landed.blockchain_id AND payout.kind = 'payout' AND payout.status = 'confirmed'
	   AND payout.chain_transaction_id <> ` + transaction + `
	   AND settled_on.id = payout.chain_transaction_id AND settled_on.state = 'reverted'`
}

// PayoutOffChain says the ledger's count of the asset (both arguments are SQL expressions) waits for a payout a reorg
// undid, so no Count or gap credit may book its money as new: a confirmed one with no transaction confirmed now, or
// whose own landed again and failed (until a person fails it), and a failed one that may charge its fee again or landed
// again and is still to confirm.
func PayoutOffChain(network, asset string) string {
	return `(SELECT EXISTS (
	     SELECT 1 FROM ` + UnconfirmedByReorg("target.network", "payout") + `
	      WHERE payout.kind = 'payout' AND target.asset IN (
	            SELECT chain_asset_id FROM ledger_postings WHERE withdrawal_id = payout.id OFFSET 0)
	        AND CASE payout.status
	            WHEN 'confirmed' THEN NOT EXISTS (
	                SELECT 1 FROM (
	                       SELECT blockchain_id, tx_hash FROM signed_transaction_intents
	                        WHERE withdrawal_id = payout.id OFFSET 0) AS version
	                 WHERE ` + transactionIs("version.blockchain_id", "version.tx_hash", "= 'confirmed'") + `)
	            WHEN 'failed' THEN unconfirmed.state <> 'reverted' OR ` + MayLandAgain("payout") + ` END)
	 OR EXISTS (
	     SELECT 1 FROM (
	            SELECT chain_transaction_id FROM treasury_incidents
	             WHERE blockchain_id = target.network AND chain_asset_id = target.asset
	               AND kind = 'confirmed_payout_failed' OFFSET 0) AS failed
	      CROSS JOIN LATERAL (
	            SELECT id, kind, status FROM withdrawals WHERE chain_transaction_id = failed.chain_transaction_id
	            OFFSET 0) AS payout
	      WHERE payout.kind = 'payout' AND payout.status = 'confirmed'
	        AND public.withdrawal_transaction_outcome(payout.id, failed.chain_transaction_id) IS FALSE)
	  FROM (SELECT CAST(` + network + ` AS uuid) AS network, CAST(` + asset + ` AS uuid) AS asset) AS target)`
}
