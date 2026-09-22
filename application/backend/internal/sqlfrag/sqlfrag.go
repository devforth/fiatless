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
