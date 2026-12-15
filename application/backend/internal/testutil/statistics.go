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
