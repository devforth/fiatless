package testutil

import (
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A live install's planner statistics: every table analyzed but the network catalogs, which take a few rows once and
// never reach autovacuum's threshold.
func LiveStatistics(t *testing.T, db *gorm.DB) {
	t.Helper()
	MustExec(t, db, `VACUUM ANALYZE`)
	NeverAnalyzed(t, db, "chains", "blockchains", "chain_assets", "chain_runtime_identities", "chain_signer_bindings", "coins")
}

// NeverAnalyzed takes the tables' planner statistics away: a new install, or a restored one, before autovacuum's pass.
func NeverAnalyzed(t *testing.T, db *gorm.DB, tables ...string) {
	t.Helper()
	for _, table := range tables {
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

// The calls of a function made while run holds the transaction, as the api's role: its triggers' calls included.
func FunctionCalls(t *testing.T, db *gorm.DB, function string, run func(tx *gorm.DB)) int64 {
	t.Helper()
	var database string
	if err := db.Raw(`SELECT current_database()`).Row().Scan(&database); err != nil {
		t.Fatal(err)
	}
	// track_functions is a superuser's to set: on the database, for the role's next login.
	sharedMu.RLock()
	admin := shared.admin
	sharedMu.RUnlock()
	MustExec(t, admin, `ALTER DATABASE `+database+` SET track_functions = 'all'`)
	var calls int64
	WithPostgresRole(t, db, PostgresRuntimeRole, func(runtime *gorm.DB) {
		if err := runtime.Transaction(func(tx *gorm.DB) error {
			run(tx)
			return tx.Raw(`SELECT COALESCE(sum(calls), 0) FROM pg_stat_xact_user_functions WHERE funcname = ?`, function).
				Row().Scan(&calls)
		}); err != nil {
			t.Fatalf("count the calls of %s: %v", function, err)
		}
	})
	return calls
}

// SettledCopies adds count payouts like the settled one, each with a transaction, an intent and, where it holds one, a
// nonce of its own: the history a query must not read whole.
func SettledCopies(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID, count int) {
	t.Helper()
	const hash = `'tx_hash', left(one.tx_hash, -64) || encode(sha256(convert_to('copy-' || i, 'UTF8')), 'hex')`
	for _, copied := range []struct{ table, key, own string }{
		{"chain_transactions", "id = (SELECT chain_transaction_id FROM withdrawals WHERE id = ?)",
			`'id', md5('copy-t' || i)::uuid, ` + hash},
		{"withdrawals", "id = ?", `'id', md5('copy-w' || i)::uuid, 'external_id', 'copy-' || i,
			'chain_transaction_id', md5('copy-t' || i)::uuid, ` + hash},
		{"evm_nonce_allocations", "withdrawal_id = ?", `'id', md5('copy-a' || i)::uuid,
			'withdrawal_id', md5('copy-w' || i)::uuid, 'nonce', 1000 + i, 'allocation_fencing_token', 1000 + i`},
		{"signed_transaction_intents", "withdrawal_id = ?", `'id', md5('copy-i' || i)::uuid,
			'withdrawal_id', md5('copy-w' || i)::uuid, ` + hash + `,
			'evm_nonce_allocation_id', CASE WHEN one.evm_nonce_allocation_id IS NOT NULL THEN md5('copy-a' || i)::uuid END,
			'signed_transaction_sha256', sha256(convert_to('copy-' || i, 'UTF8'))`},
	} {
		WithTriggersDisabled(t, db, copied.table, func(tx *gorm.DB) {
			MustExec(t, tx, `
				INSERT INTO `+copied.table+`
				SELECT (jsonb_populate_record(one, jsonb_build_object(`+copied.own+`))).*
				  FROM `+copied.table+` AS one, generate_series(1, ?) AS i WHERE one.`+copied.key, count, withdrawalID)
		})
	}
}
