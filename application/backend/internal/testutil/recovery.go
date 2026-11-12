package testutil

import (
	"fmt"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// OpenRecoveryHold opens a point-in-time recovery as recovery-begin does; accept closes it as recovery-accept does.
func OpenRecoveryHold(t *testing.T, db *gorm.DB) (accept func()) {
	t.Helper()
	opened, hold := uuid.New(), uuid.New()
	MustExec(t, db, `
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at)
		VALUES (?, 'admin_user', 'cli:recovery-test', 'recovery.opened', 'recovery_hold', ?, '{}', now())`,
		opened, hold.String())
	MustExec(t, db, `
		INSERT INTO recovery_holds (id, cause, restored_through, opened_by, open_reason, open_audit_event_id)
		VALUES (?, 'declared', now(), 'cli:recovery-test', 'a test restore', ?)`, hold, opened)
	return func() {
		t.Helper()
		accepted := uuid.New()
		MustExec(t, db, `
			INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at)
			VALUES (?, 'admin_user', 'cli:recovery-test', 'recovery.accepted', 'recovery_hold', ?, '{}', now())`,
			accepted, hold.String())
		MustExec(t, db, `
			UPDATE recovery_holds SET accepted_by = 'cli:recovery-test', accept_reason = 'checked',
			       accept_audit_event_id = ?, accepted_at = clock_timestamp() WHERE id = ?`, accepted, hold)
	}
}

// Dump copies db as it stands, as a dump taken now would; restore builds a new database from that copy, as restoring
// the dump into a new instance does. The copy closes db's idle connections: PostgreSQL copies no database in use.
func Dump(t *testing.T, db *gorm.DB) (restore func(t *testing.T) *gorm.DB) {
	t.Helper()
	sharedMu.RLock()
	s := shared
	sharedMu.RUnlock()
	if s == nil {
		t.Fatal("shared postgres not started; call testutil.StartSharedPostgres() in TestMain")
	}
	var source string
	if err := db.Raw(`SELECT current_database()`).Scan(&source).Error; err != nil {
		t.Fatalf("name the database to dump: %v", err)
	}
	pool, err := db.DB()
	if err != nil {
		t.Fatalf("reach the connection pool: %v", err)
	}
	pool.SetMaxIdleConns(0)
	defer pool.SetMaxIdleConns(2)
	dump := fmt.Sprintf("%s%d", s.dbPrefix, dbSeq.Add(1))
	if err := s.admin.Exec(fmt.Sprintf("CREATE DATABASE %s TEMPLATE %s OWNER %s STRATEGY FILE_COPY",
		dump, source, PostgresSchemaOwner)).Error; err != nil {
		t.Fatalf("dump %s: %v", source, err)
	}
	t.Cleanup(func() {
		if err := s.admin.Exec(fmt.Sprintf("DROP DATABASE IF EXISTS %s WITH (FORCE)", dump)).Error; err != nil {
			t.Logf("drop the dump %s: %v", dump, err)
		}
	})
	return func(t *testing.T) *gorm.DB {
		t.Helper()
		return newDatabaseFrom(t, s, dump)
	}
}

// Replay writes into to what from's scanner holds of transaction txHash on the network, its block, row, events and
// effects, as to's scanner writes them when it reads that block again: confirmed as in from, at its first generation.
func Replay(t *testing.T, from, to *gorm.DB, blockchainID uuid.UUID, txHash string) uuid.UUID {
	t.Helper()
	var transaction uuid.UUID
	if err := from.Raw(`SELECT id FROM chain_transactions WHERE blockchain_id = ? AND tx_hash = ?`,
		blockchainID, txHash).Row().Scan(&transaction); err != nil {
		t.Fatalf("find %s to replay: %v", txHash, err)
	}
	for _, rows := range []struct{ table, query string }{
		{"chain_blocks", `SELECT to_jsonb(block)::text FROM chain_blocks AS block
			JOIN chain_transactions AS landed ON landed.inclusion_block_id = block.id WHERE landed.id = ?`},
		{"chain_transactions", `SELECT (to_jsonb(landed) || '{"canonicality_generation": 0}')::text
			FROM chain_transactions AS landed WHERE landed.id = ?`},
		{"chain_events", `SELECT to_jsonb(event)::text FROM chain_events AS event
			WHERE event.chain_transaction_id = ? ORDER BY event.id`},
		{"chain_effects", `SELECT to_jsonb(effect)::text FROM chain_effects AS effect
			JOIN chain_events AS event ON event.id = effect.event_id
			WHERE event.chain_transaction_id = ? ORDER BY effect.event_id, effect.effect_index`},
	} {
		var records []string
		if err := from.Raw(rows.query, transaction).Scan(&records).Error; err != nil {
			t.Fatalf("read %s's %s: %v", txHash, rows.table, err)
		}
		for _, record := range records {
			MustExec(t, to, fmt.Sprintf(`INSERT INTO %[1]s SELECT * FROM jsonb_populate_record(NULL::%[1]s, ?::jsonb)
				ON CONFLICT DO NOTHING`, rows.table), record)
		}
	}
	return transaction
}
