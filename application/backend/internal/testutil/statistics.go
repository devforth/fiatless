package testutil

import (
	"testing"

	"gorm.io/gorm"
)

// A live install's planner statistics: every table analyzed but the network catalogs, which take a few rows once and
// never reach autovacuum's threshold.
func LiveStatistics(t *testing.T, db *gorm.DB) {
	t.Helper()
	MustExec(t, db, `VACUUM ANALYZE`)
	for _, table := range []string{"chains", "blockchains", "chain_assets", "chain_runtime_identities",
		"chain_signer_bindings", "coins"} {
		MustExec(t, db, `SELECT pg_clear_relation_stats('public', ?)`, table)
		MustExec(t, db, `
			SELECT pg_clear_attribute_stats('public', ?, attname::text, false) FROM pg_attribute
			 WHERE attrelid = ('public.' || ?)::regclass AND attnum > 0 AND NOT attisdropped`, table, table)
	}
}

// The rows and index entries of tables the transaction has read, and what this backend read before it and has not yet
// flushed: count from a baseline. Rows alone miss an index-only scan, which fetches none however long the index.
func RowsRead(t testing.TB, tx *gorm.DB, tables ...string) int64 {
	t.Helper()
	var total int64
	for _, table := range tables {
		var read int64
		if err := tx.Raw(`
			SELECT seq_tup_read + COALESCE(idx_tup_fetch, 0) + COALESCE((
			       SELECT sum(pg_stat_get_xact_tuples_returned(indexrelid)) FROM pg_index WHERE indrelid = relid), 0)
			  FROM pg_stat_xact_user_tables WHERE relid = ('public.' || ?)::regclass`, table).
			Row().Scan(&read); err != nil {
			t.Fatalf("count the transaction's reads of %s: %v", table, err)
		}
		total += read
	}
	return total
}
