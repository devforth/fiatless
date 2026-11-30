package confirmationworker

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// Round 28's R28-SCALE-LATE-CLAIM: with nothing pending, every confirmation run read each payout of the network for
// one to announce, so past about half a million settled payouts on stale statistics an EVM run had no time left for
// the late work and the treasury gate. A payout's announcement is now late work like any other: an idle run reads no
// payout, and one queued for its announcement reads its own rows, on statistics from before the payouts, none, and
// fresh ones.
func TestAnIdlePassReadsNoPayoutItWasNotGiven(t *testing.T) {
	t.Parallel()
	const payouts = 6000
	fixture := settledOutsideTronPayout(t)
	db := fixture.db
	// Statistics of the one-payout network, before the others.
	mustExec(t, db, `ANALYZE`)
	tables := []string{"chain_transactions", "withdrawals", "signed_transaction_intents",
		"project_chain_transaction_roles", "outbox_events", "late_work_transactions"}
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
	for index, stats := range []struct{ name, sql string }{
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
		// A customer address made at a settled payout's destination: the naming gives its transaction a deposit role.
		announced := clonedTransaction(t, db, index+1)
		mustExec(t, db, `INSERT INTO project_chain_transaction_roles (chain_transaction_id, blockchain_id, role)
			VALUES (?, ?, 'deposit')`, announced, fixture.blockchainID)
		read, err := pass()
		if err != nil || read > 16 {
			t.Fatalf("statistics %s: the pass announcing one payout read %d intents (%v), want its own few",
				stats.name, read, err)
		}
		t.Logf("statistics %s: the pass announcing one payout read %d intents", stats.name, read)
		if read, err := pass(); !errors.Is(err, ErrNoTransaction) || read > 16 {
			t.Fatalf("statistics %s: the pass after it read %d intents (%v), want nothing left", stats.name, read, err)
		}
		if events := transactionEvents(t, lateLinkFixture{db: db, transactionID: announced}, ""); len(events) != 1 ||
			events[0].Type != "transaction.confirmed" {
			t.Fatalf("statistics %s: the payout's transaction events %+v, want one transaction.confirmed",
				stats.name, events)
		}
	}
}

// M29-141: a payout's status move queues its transactions, found by network and hash. On statistics of the one-payout
// network that probe went through an index that leads with the network and read its transactions up to the match, all
// of them for a payout whose transaction has not landed (48,622 buffers, 91-349 ms at 1,000,000). By hash alone it
// reads the payout's own, on statistics from before the payouts, none and fresh ones.
func TestAPayoutsStatusMoveReadsOnlyItsOwnTransaction(t *testing.T) {
	t.Parallel()
	const payouts = 6000
	fixture := settledOutsideTronPayout(t)
	db := fixture.db
	mustExec(t, db, `ANALYZE`)
	tables := []string{"chain_transactions", "withdrawals", "signed_transaction_intents", "late_work_transactions"}
	for _, table := range tables {
		mustExec(t, db, `ALTER TABLE `+table+` SET (autovacuum_enabled = false)`)
	}
	cloneSettledPayouts(t, db, fixture, payouts)
	// The transaction rows one copy's status move reads, its transaction landed or not; rolled back. Only the queueing
	// trigger fires, as the lifecycle's guards would refuse the move.
	moved := func(copy int, landed bool) (read int64, queued int64) {
		t.Helper()
		rolledBack := errors.New("rolled back")
		if err := db.Transaction(func(tx *gorm.DB) error {
			for _, statement := range []string{
				`ALTER TABLE withdrawals DISABLE TRIGGER USER`,
				`ALTER TABLE withdrawals ENABLE TRIGGER withdrawals_queue_late_work`,
				`ALTER TABLE signed_transaction_intents DISABLE TRIGGER USER`,
			} {
				if err := tx.Exec(statement).Error; err != nil {
					return err
				}
			}
			if !landed {
				if err := tx.Exec(`UPDATE signed_transaction_intents SET tx_hash = 'e' || lpad(to_hex(?::int), 63, '0')
					WHERE withdrawal_id = md5('late-payout-w' || ?::int)::uuid`, copy, copy).Error; err != nil {
					return err
				}
			}
			counted := func() (rows int64, err error) {
				err = tx.Raw(`SELECT seq_tup_read + COALESCE(idx_tup_fetch, 0) FROM pg_stat_xact_user_tables
					WHERE relid = 'public.chain_transactions'::regclass`).Row().Scan(&rows)
				return rows, err
			}
			before, err := counted()
			if err != nil {
				return err
			}
			if err := tx.Exec(`UPDATE withdrawals SET status = 'confirming', completed_at = NULL
				WHERE id = md5('late-payout-w' || ?::int)::uuid`, copy).Error; err != nil {
				return err
			}
			after, err := counted()
			if err != nil {
				return err
			}
			read = after - before
			if err := tx.Raw(`SELECT count(*) FROM late_work_transactions WHERE chain_transaction_id = ?`,
				clonedTransaction(t, db, copy)).Row().Scan(&queued); err != nil {
				return err
			}
			return rolledBack
		}); !errors.Is(err, rolledBack) {
			t.Fatalf("move copy %d's status: %v", copy, err)
		}
		return read, queued
	}
	for _, stats := range []struct{ name, sql string }{
		{"from before the payouts", `SELECT 1`},
		{"absent", `SELECT count(pg_clear_relation_stats('public', relname::text)) FROM pg_class
		             WHERE relnamespace = 'public'::regnamespace AND relname IN ('` + strings.Join(tables, "', '") + `')`},
		{"fresh", `ANALYZE ` + strings.Join(tables, ", ")},
	} {
		mustExec(t, db, stats.sql)
		for _, landed := range []bool{true, false} {
			read, queued := moved(payouts-7, landed)
			if read > 2 || (queued == 1) != landed {
				t.Fatalf("statistics %s, transaction landed %t: the status move read %d transaction rows and queued "+
					"%d, want at most its own and it queued only once landed", stats.name, landed, read, queued)
			}
		}
	}
}

// A chunk of queued payouts reads its own rows, on statistics from before the payouts, none and fresh ones: never the
// queue again (a lookup of each locked row walked the queue's whole index), no payout through the index of the signed
// bytes (by network and hash, every payout of the network was read for each), and no announcement probe reads every
// announcement (an EXISTS without OFFSET 0 was hashed over its whole table once per chunk).
func TestAChunkOfQueuedPayoutsReadsOnlyItsOwnRows(t *testing.T) {
	t.Parallel()
	const payouts, announcements, chunk = 6000, 20000, 256
	fixture := settledOutsideTronPayout(t)
	db := fixture.db
	mustExec(t, db, `ANALYZE`)
	tables := []string{"chain_transactions", "withdrawals", "signed_transaction_intents",
		"project_chain_transaction_roles", "outbox_events", "late_work_transactions"}
	for _, table := range tables {
		mustExec(t, db, `ALTER TABLE `+table+` SET (autovacuum_enabled = false)`)
	}
	cloneSettledPayouts(t, db, fixture, payouts)
	// Other transactions' announcements, as a network's history holds them; the harness checks each event it finds.
	testutil.WithTriggersDisabled(t, db, "outbox_events", func(tx *gorm.DB) {
		mustExec(t, tx, `
			INSERT INTO outbox_events (id, deduplication_key, event_type, aggregate_type, aggregate_id, payload,
			    occurred_at, available_at, created_at, published_at)
			SELECT md5('announced-' || i)::uuid, 'announced:' || i, 'transaction.confirmed', 'chain_transaction',
			       md5('other-' || i)::uuid::text, '{}', now(), now(), now(), now()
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
				lockedLateWork(t, tx, fixture.blockchainID, chunk), fixture.blockchainID, false).Scan(&plan).Error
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

// A role given to a settled payout's transaction after its late work was read makes it announced: the history walk of
// a customer address made at its destination names the credit there.
func TestARoleAddedAfterTheLateWorkWasReadQueuesTheAnnouncement(t *testing.T) {
	t.Parallel()
	fixture := settledOutsideTronPayout(t)
	read := lateLinkFixture{db: fixture.db, transactionID: fixture.transactionID}
	if events := transactionEvents(t, read, ""); len(events) != 0 || lateWorkQueued(t, fixture.db, fixture.transactionID) {
		t.Fatalf("premise: events %+v and queued %t, want neither", events,
			lateWorkQueued(t, fixture.db, fixture.transactionID))
	}
	mustExec(t, fixture.db, `INSERT INTO project_chain_transaction_roles (chain_transaction_id, blockchain_id, role)
		VALUES (?, ?, 'deposit')`, fixture.transactionID, fixture.blockchainID)
	if result, err := drainAsRuntime(t, fixture.db, fixture.blockchainID, lateLinkStream); err != nil ||
		result.Processed != 1 {
		t.Fatalf("the drain after the role = %+v, %v; want the announcement claimed once", result, err)
	}
	if events := transactionEvents(t, read, ""); len(events) != 1 || events[0].Type != "transaction.confirmed" {
		t.Fatalf("events %+v, want one transaction.confirmed", events)
	}
}

// A transaction's roles are its only visibility rows: each role queues its transaction, a sweep role takes an internal
// move's landing off its list, and no mirror table is left.
func TestTheRolesAloneQueueATransactionsLateWork(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	var triggers []string
	if err := db.Raw(`SELECT tgname FROM pg_trigger
		WHERE tgrelid = 'public.project_chain_transaction_roles'::regclass AND NOT tgisinternal ORDER BY tgname`).
		Scan(&triggers).Error; err != nil {
		t.Fatal(err)
	}
	var mirror bool
	if err := db.Raw(`SELECT to_regclass('public.project_chain_transactions') IS NOT NULL`).
		Scan(&mirror).Error; err != nil {
		t.Fatal(err)
	}
	want := []string{"project_chain_transaction_roles_immutable", "project_chain_transaction_roles_queue_late_work",
		"project_chain_transaction_roles_settle_landings"}
	if !slices.Equal(triggers, want) || mirror {
		t.Fatalf("the roles' triggers are %v and the mirror table exists: %t; want %v and no mirror", triggers, mirror, want)
	}
}

// Migration 141 queues what the late payout claim could still announce on the day it applies, or it would never be
// announced: a settled payout to a customer address whose confirmation was held; not one still held, which its status
// move queues, nor one to an outside address, nor one announced already.
func TestTheMigrationQueuesThePayoutsItCouldStillAnnounce(t *testing.T) {
	t.Parallel()
	backfill := latePayoutBackfill(t)
	for _, customer := range []bool{true, false} {
		t.Run(map[bool]string{true: "customer address", false: "outside address"}[customer], func(t *testing.T) {
			fixture := seedTronNetwork(t)
			landTronPayout(t, &fixture, customer)
			processor, err := NewProcessor(fixture.db, "late-payout-backfill")
			if err != nil {
				t.Fatal(err)
			}
			if err := processor.ProcessNext(context.Background(), fixture.blockchainID, lateLinkStream); err != nil {
				t.Fatalf("confirm the payout's transaction: %v", err)
			}
			mustExec(t, fixture.db, `DELETE FROM late_work_transactions`)
			mustExec(t, fixture.db, backfill)
			if lateWorkQueued(t, fixture.db, fixture.transactionID) {
				t.Fatal("the backfill queued a transaction its payout still holds")
			}
			if err := fixture.store.SettleNext(context.Background(), "tron-settler"); err != nil {
				t.Fatalf("settle the Tron payout: %v", err)
			}
			// The day the migration applies: settled, unannounced, and nothing queued.
			mustExec(t, fixture.db, `DELETE FROM late_work_transactions`)
			mustExec(t, fixture.db, backfill)
			if queued := lateWorkQueued(t, fixture.db, fixture.transactionID); queued != customer {
				t.Fatalf("the backfill queued the payout's transaction: %t, want %t", queued, customer)
			}
			if result, err := drainAsRuntime(t, fixture.db, fixture.blockchainID, lateLinkStream); err != nil ||
				result.Disposition != DrainCaughtUp {
				t.Fatalf("drain = %+v, %v", result, err)
			}
			events := transactionEvents(t, lateLinkFixture{db: fixture.db, transactionID: fixture.transactionID}, "")
			if customer != (len(events) == 1) || len(events) > 1 {
				t.Fatalf("events %+v, want one transaction.confirmed only to a customer address", events)
			}
			mustExec(t, fixture.db, backfill)
			if lateWorkQueued(t, fixture.db, fixture.transactionID) {
				t.Fatal("the backfill queued a transaction announced already, or one never to be announced")
			}
		})
	}
}

// Migration 141's backfill statement, by the file's name whatever its version.
func latePayoutBackfill(t *testing.T) string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(testutil.MigrationsDir(t),
		"*_a_payouts_announcement_waits_in_the_late_work_queue.up.sql"))
	if err != nil || len(files) != 1 {
		t.Fatalf("the late payout migration: %v (%v)", files, err)
	}
	raw, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	_, backfill, found := strings.Cut(string(raw), "-- What the late payout claim could still announce")
	backfill, _, cut := strings.Cut(backfill, "\nCOMMIT;")
	if !found || !cut || !strings.Contains(backfill, "INSERT INTO public.late_work_transactions") {
		t.Fatalf("the late payout backfill not found:\n%s", backfill)
	}
	return backfill[strings.Index(backfill, "INSERT INTO"):]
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

// The i-th copy's transaction.
func clonedTransaction(t *testing.T, db *gorm.DB, i int) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := db.Raw(`SELECT md5('late-payout-' || ?::int)::uuid`, i).Row().Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// Copies of the settled payout's transaction, payout, intent and role, read long ago: none queued.
func cloneSettledPayouts(t *testing.T, db *gorm.DB, fixture tronReorgFixture, payouts int) {
	t.Helper()
	tables := []string{"chain_transactions", "withdrawals", "signed_transaction_intents", "project_chain_transaction_roles"}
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
			INSERT INTO project_chain_transaction_roles
			SELECT (jsonb_populate_record(given, jsonb_build_object('chain_transaction_id', md5('late-payout-' || i)::uuid))).*
			  FROM project_chain_transaction_roles AS given, generate_series(1, ?::int) AS i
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
