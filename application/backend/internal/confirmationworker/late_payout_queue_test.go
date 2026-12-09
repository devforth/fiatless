package confirmationworker

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// Round 28's R28-SCALE-LATE-CLAIM: with nothing pending, every confirmation run read each payout of the network for
// one to announce, so past about half a million settled payouts on stale statistics an EVM run had no time left for
// the late work and the treasury gate. A payout is never announced now, and an idle run reads no payout, on statistics
// from before the payouts, none, and fresh ones.
func TestAnIdlePassReadsNoPayoutItWasNotGiven(t *testing.T) {
	t.Parallel()
	const payouts = 6000
	fixture := settledOutsideTronPayout(t)
	db := fixture.db
	// Statistics of the one-payout network, before the others.
	mustExec(t, db, `ANALYZE`)
	tables := []string{"chain_transactions", "withdrawals", "signed_transaction_intents",
		"ledger_chain_transaction_roles", "outbox_events", "late_work_transactions"}
	for _, table := range tables {
		mustExec(t, db, `ALTER TABLE `+table+` SET (autovacuum_enabled = false)`)
	}
	cloneSettledPayouts(t, db, fixture, payouts)
	// Every connection of the seeding's pool reports what it read, so none lands inside a pass below.
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	var held []*sql.Conn
	for range pool.Stats().OpenConnections {
		conn, err := pool.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := conn.ExecContext(t.Context(), `SELECT pg_stat_force_next_flush()`); err != nil {
			t.Fatal(err)
		}
		held = append(held, conn)
	}
	for _, conn := range held {
		_ = conn.Close()
	}

	// The worker as deployed, on one connection, so its reads are its backend's.
	runtime, err := gorm.Open(postgres.Open(testutil.PostgresRoleDSN(t, db, testutil.PostgresRuntimeRole)),
		&gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := runtime.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	processor, err := NewProcessor(runtime, "late-payout-queue")
	if err != nil {
		t.Fatal(err)
	}
	// Intents read so far by the worker's backend: seen once it flushes its counters.
	intentsRead := func() int64 {
		t.Helper()
		mustExec(t, runtime, `SELECT pg_stat_force_next_flush()`)
		var read int64
		if err := db.Raw(`
			SELECT table_read.seq_tup_read + COALESCE((
			       SELECT sum(index_read.idx_tup_read) FROM pg_stat_user_indexes AS index_read
			        WHERE index_read.relid = table_read.relid), 0)
			  FROM pg_stat_user_tables AS table_read
			 WHERE table_read.relid = 'public.signed_transaction_intents'::regclass`).Scan(&read).Error; err != nil {
			t.Fatal(err)
		}
		return read
	}
	pass := func() (int64, error) {
		t.Helper()
		before := intentsRead()
		err := processor.ProcessNext(context.Background(), fixture.blockchainID, lateLinkStream)
		return intentsRead() - before, err
	}
	for _, stats := range []struct{ name, sql string }{
		{"from before the payouts", `SELECT 1`},
		{"absent", `SELECT count(pg_clear_relation_stats('public', relname::text)) FROM pg_class
		             WHERE relnamespace = 'public'::regnamespace AND relname IN ('` + strings.Join(tables, "', '") + `')`},
		{"fresh", `ANALYZE ` + strings.Join(tables, ", ")},
	} {
		mustExec(t, db, stats.sql)
		if read, err := pass(); !errors.Is(err, ErrNoTransaction) || read != 0 {
			t.Fatalf("statistics %s: an idle pass over %d settled payouts read %d of their intents (%v), want none",
				stats.name, payouts, read, err)
		}
	}
}

// A chunk of queued payouts reads its own rows, on statistics from before the payouts, none and fresh ones: never the
// queue again (a lookup of each locked row walked the queue's whole index), and no payout, intent or announcement
// beyond its own (each was once read through an index of the whole network, or hashed over its whole table).
func TestAChunkOfQueuedPayoutsReadsOnlyItsOwnRows(t *testing.T) {
	t.Parallel()
	const payouts, announcements, chunk = 6000, 20000, 256
	fixture := settledOutsideTronPayout(t)
	db := fixture.db
	mustExec(t, db, `ANALYZE`)
	tables := []string{"chain_transactions", "withdrawals", "signed_transaction_intents",
		"ledger_chain_transaction_roles", "outbox_events", "late_work_transactions"}
	for _, table := range tables {
		mustExec(t, db, `ALTER TABLE `+table+` SET (autovacuum_enabled = false)`)
	}
	cloneSettledPayouts(t, db, fixture, payouts)
	// Other transactions' announcements, as a network's history holds them; the harness checks each event it finds.
	testutil.WithTriggersDisabled(t, db, "outbox_events", func(tx *gorm.DB) {
		mustExec(t, tx, `
			INSERT INTO outbox_events (id, deduplication_key, event_type, aggregate_type, aggregate_id, payload,
			    occurred_at, created_at, published_at)
			SELECT md5('announced-' || i)::uuid, 'announced:' || i, 'transaction.confirmed', 'chain_transaction',
			       md5('other-' || i)::uuid::text, '{}', now(), now(), now()
			  FROM generate_series(1, ?::int) AS i`, announcements)
	})
	t.Cleanup(func() {
		testutil.WithTriggersDisabled(t, db, "outbox_events", func(tx *gorm.DB) {
			mustExec(t, tx, `DELETE FROM outbox_events WHERE deduplication_key LIKE 'announced:%'`)
		})
	})
	mustExec(t, db, `INSERT INTO late_work_transactions (chain_transaction_id, blockchain_id)
		SELECT md5('late-payout-' || i)::uuid, ? FROM generate_series(1, ?::int) AS i`, fixture.blockchainID, payouts)
	for _, stats := range []struct{ name, sql string }{
		{"from before the payouts", `SELECT 1`},
		{"absent", `SELECT count(pg_clear_relation_stats('public', relname::text)) FROM pg_class
		             WHERE relnamespace = 'public'::regnamespace AND relname IN ('` + strings.Join(tables, "', '") + `')`},
		{"fresh", `ANALYZE ` + strings.Join(tables, ", ")},
	} {
		mustExec(t, db, stats.sql)
		var plan string
		if err := db.Transaction(func(tx *gorm.DB) error {
			return tx.Raw("EXPLAIN (ANALYZE, FORMAT JSON) "+lateWorkSQL, fixture.blockchainID,
				lockedLateWork(t, tx, fixture.blockchainID, chunk), fixture.blockchainID).Scan(&plan).Error
		}); err != nil {
			t.Fatal(err)
		}
		var explained []struct {
			Plan map[string]any `json:"Plan"`
		}
		if err := json.Unmarshal([]byte(plan), &explained); err != nil || len(explained) != 1 {
			t.Fatalf("decode EXPLAIN output: %v\n%s", err, plan)
		}
		// Rows each table's scans returned or filtered out, over all their loops.
		read := map[string]float64{}
		for _, node := range planNodes(explained[0].Plan) {
			relation, _ := node["Relation Name"].(string)
			if relation == "late_work_transactions" {
				t.Fatalf("statistics %s: the chunk's read reads the queue again\n%s", stats.name, plan)
			}
			loops, _ := node["Actual Loops"].(float64)
			rows, _ := node["Actual Rows"].(float64)
			removed, _ := node["Rows Removed by Filter"].(float64)
			read[relation] += loops * (rows + removed)
		}
		for _, table := range []string{"outbox_events", "withdrawals", "signed_transaction_intents", "deposit_wallets"} {
			if read[table] > 4*chunk {
				t.Fatalf("statistics %s: a chunk of %d queued payouts read %.0f rows of %s, want its own few\n%s",
					stats.name, chunk, read[table], table, plan)
			}
		}
		t.Logf("statistics %s: a chunk of %d queued payouts read %.0f intents, %.0f payouts and %.0f announcements",
			stats.name, chunk, read["signed_transaction_intents"], read["withdrawals"], read["outbox_events"])
	}
}

// A transaction's roles are its only visibility rows: each role queues its transaction, a sweep role takes an internal
// move's landing off its list, and no mirror table is left.
func TestTheRolesAloneQueueATransactionsLateWork(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	var triggers []string
	if err := db.Raw(`SELECT tgname FROM pg_trigger
		WHERE tgrelid = 'public.ledger_chain_transaction_roles'::regclass AND NOT tgisinternal ORDER BY tgname`).
		Scan(&triggers).Error; err != nil {
		t.Fatal(err)
	}
	var mirror bool
	if err := db.Raw(`SELECT to_regclass('public.ledger_chain_transactions') IS NOT NULL`).
		Scan(&mirror).Error; err != nil {
		t.Fatal(err)
	}
	want := []string{"ledger_chain_transaction_roles_immutable", "ledger_chain_transaction_roles_queue_late_work",
		"ledger_chain_transaction_roles_settle_landings"}
	if !slices.Equal(triggers, want) || mirror {
		t.Fatalf("the roles' triggers are %v and the mirror table exists: %t; want %v and no mirror", triggers, mirror, want)
	}
}

// A Tron payout to an outside address, confirmed, settled and its late work read: nothing announced, nothing queued.
func settledOutsideTronPayout(t *testing.T) tronReorgFixture {
	t.Helper()
	fixture := seedTronNetwork(t)
	landTronPayout(t, &fixture, false)
	if result, err := drainAsRuntime(t, fixture.db, fixture.blockchainID, lateLinkStream); err != nil ||
		result.Processed != 1 {
		t.Fatalf("confirm the payout's transaction = %+v, %v", result, err)
	}
	if err := fixture.store.SettleNext(context.Background(), "tron-settler"); err != nil {
		t.Fatalf("settle the Tron payout: %v", err)
	}
	if result, err := drainAsRuntime(t, fixture.db, fixture.blockchainID, lateLinkStream); err != nil ||
		result.Disposition != DrainCaughtUp {
		t.Fatalf("read the settled payout's late work = %+v, %v", result, err)
	}
	return fixture
}

// Copies of the settled payout's transaction, payout, intent and role, read long ago: none queued.
func cloneSettledPayouts(t *testing.T, db *gorm.DB, fixture tronReorgFixture, payouts int) {
	t.Helper()
	tables := []string{"chain_transactions", "withdrawals", "signed_transaction_intents", "ledger_chain_transaction_roles"}
	if err := db.Transaction(func(tx *gorm.DB) error {
		for _, table := range tables {
			if err := tx.Exec(`ALTER TABLE ` + table + ` DISABLE TRIGGER USER`).Error; err != nil {
				return err
			}
			// The custody totals and kept landings follow the copies, as they follow every writer.
			if err := testutil.EnableTotalsTriggers(tx, table); err != nil {
				return err
			}
		}
		for _, clone := range []struct {
			sql      string
			template uuid.UUID
		}{{`
			INSERT INTO chain_transactions
			SELECT (jsonb_populate_record(landed, jsonb_build_object(
			           'id', md5('late-payout-' || i)::uuid, 'tx_hash', 'f' || lpad(to_hex(i), 63, '0'),
			           'created_at', landed.created_at - interval '1 day' + i * interval '1 microsecond'))).*
			  FROM chain_transactions AS landed, generate_series(1, ?::int) AS i WHERE landed.id = ?`,
			fixture.transactionID}, {`
			INSERT INTO withdrawals
			SELECT (jsonb_populate_record(payout, jsonb_build_object(
			           'id', md5('late-payout-w' || i)::uuid, 'external_id', 'late-payout-' || i,
			           'chain_transaction_id', md5('late-payout-' || i)::uuid, 'tx_hash', 'f' || lpad(to_hex(i), 63, '0')))).*
			  FROM withdrawals AS payout, generate_series(1, ?::int) AS i WHERE payout.id = ?`, fixture.withdrawalID}, {`
			INSERT INTO signed_transaction_intents
			SELECT (jsonb_populate_record(intent, jsonb_build_object(
			           'id', md5('late-payout-i' || i)::uuid, 'withdrawal_id', md5('late-payout-w' || i)::uuid,
			           'tx_hash', 'f' || lpad(to_hex(i), 63, '0'),
			           'signed_transaction_sha256', '\x' || md5('late-payout-s' || i) || md5('late-payout-t' || i)))).*
			  FROM signed_transaction_intents AS intent
			  JOIN chain_transactions AS landed ON landed.blockchain_id = intent.blockchain_id AND landed.tx_hash = intent.tx_hash,
			       generate_series(1, ?::int) AS i
			 WHERE landed.id = ?`, fixture.transactionID}, {`
			INSERT INTO ledger_chain_transaction_roles
			SELECT (jsonb_populate_record(given, jsonb_build_object('chain_transaction_id', md5('late-payout-' || i)::uuid))).*
			  FROM ledger_chain_transaction_roles AS given, generate_series(1, ?::int) AS i
			 WHERE given.chain_transaction_id = ?`, fixture.transactionID},
		} {
			if err := tx.Exec(clone.sql, payouts, clone.template).Error; err != nil {
				return err
			}
		}
		for _, table := range tables {
			if err := tx.Exec(`ALTER TABLE ` + table + ` ENABLE TRIGGER USER`).Error; err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("copy the settled payout: %v", err)
	}
}
