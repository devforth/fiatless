// Package sqlfrag holds SQL fragments that more than one query site embeds
// verbatim. It is a leaf with no imports, so any package can use it without
// an import cycle. Every fragment names the alias it expects; the site
// supplies the joins, the remaining clauses and the arguments.
package sqlfrag

// HealthyCheckpoint is the twelve-condition health predicate over a
// chain_sync_checkpoints row aliased `checkpoint`: it has scanned a block,
// has observed the node heads, is caught up and is not halted. The site adds
// the blockchain, stream and allowlist_revision clauses. The same twelve
// conditions live in the enforce_healthy_canonical_checkpoint_for_reservation
// trigger and must stay in step with it. The weaker gates in
// evmsweep/tron_expired_unsent.go and solanaoutbound/worker.go are
// deliberately different and do not use this.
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

// LatestActivatedAllowlistRevision is the scalar subquery, parentheses
// included, for the newest asset_allowlist_revisions row of blockchainExpr
// activated at or before nowExpr. nowExpr is the site's own clock and stays
// a parameter: CURRENT_TIMESTAMP and clock_timestamp() differ inside a
// transaction (see dbclock), and a site that already has a db_time CTE reads
// it from there.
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
