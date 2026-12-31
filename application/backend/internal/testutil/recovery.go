package testutil

import (
	"fmt"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"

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
		MustExec(t, db, `UPDATE recovery_holds SET accepted_at = clock_timestamp() WHERE id = ?`, hold)
	}
}

// RecoveryPastItsMargin moves the open recovery's opening back past its first minutes by the database clock, which the
// accept waits for as well as the blocks; every block moves with it, so none made before it counts as made after, and
// each counts as stored when it was made.
func RecoveryPastItsMargin(t *testing.T, db *gorm.DB) {
	t.Helper()
	MustExec(t, db, `
		WITH shift AS MATERIALIZED (
		     SELECT hold.opened_at - (clock_timestamp() - interval '`+sqlfrag.RecoveryReadMargin+`' - interval '1 second')
		            AS back
		       FROM recovery_holds AS hold WHERE hold.accepted_at IS NULL),
		opening AS (UPDATE recovery_holds AS hold SET opened_at = hold.opened_at - shift.back FROM shift
		             WHERE hold.accepted_at IS NULL AND shift.back > interval '0')
		UPDATE chain_blocks AS block SET block_time = block.block_time - shift.back,
		       created_at = block.block_time - shift.back FROM shift
		 WHERE shift.back > interval '0'`)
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

// TreasuryWallet records the network's treasury at index 0 of its seed, as the api's start does, its history read.
func TreasuryWallet(t *testing.T, db *gorm.DB, networkID uuid.UUID) {
	t.Helper()
	MustExec(t, db, `INSERT INTO wallet_meta (id, blockchain_id, history_sync_status, history_sync_completed_at)
		VALUES (gen_random_uuid(), ?, 'completed', now()) ON CONFLICT DO NOTHING`, networkID)
	MustExec(t, db, `
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path, created_at, updated_at)
		SELECT gen_random_uuid(), signer.main_address, meta.id, 0, 'm/test/0', now(), now()
		  FROM chain_signer_bindings AS signer JOIN wallet_meta AS meta ON meta.blockchain_id = signer.blockchain_id
		 WHERE signer.blockchain_id = ? ON CONFLICT DO NOTHING`, networkID)
}

// NameOutflow names transaction paying as an outflow of the treasury no payout signed, for the payout's amount.
func NameOutflow(t *testing.T, db *gorm.DB, withdrawalID, paying uuid.UUID) {
	t.Helper()
	MustExec(t, db, `INSERT INTO treasury_incidents (blockchain_id, chain_transaction_id, wallet_id, chain_asset_id, amount, kind)
		SELECT blockchain_id, ?, (SELECT id FROM wallets ORDER BY derivation_index LIMIT 1), chain_asset_id, -amount,
		       'outside_outflow' FROM withdrawals WHERE id = ?`, paying, withdrawalID)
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
