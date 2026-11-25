package confirmationworker

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// R24-M1, round 24's money attacker: a writer queues a transaction by locking the row it finds, so the idle tail
// must read late work only once its chunk is locked. Read by the locking statement, a change committed while its
// ordered scan walked to the row was read at the statement's older snapshot, found nothing late, and dropped with the
// row: the deposit never posted. The scan walks every pending transaction queued ahead, as a dust storm's would be.
func TestAChangeCommittedWhileTheIdleTailLocksItsChunkIsNeverDropped(t *testing.T) {
	const history, pending = 20_000, 100_000
	f := seedConfirmedTransactionWithoutVisibility(t)
	processor, err := NewProcessor(f.db, "late-work-race")
	if err != nil {
		t.Fatal(err)
	}
	// Each one change from late work: the fixture's, not yet visible to the project; a visible one whose customer
	// effect is not named yet, as an unrequested arrival is; a visible one already posted, before a token's late event.
	unnamed, unnamedEffect := f.confirmedCopy(t, "5a")
	posted, _ := f.confirmedCopy(t, "5b")
	mustExec(t, f.db, `INSERT INTO project_chain_transaction_roles (chain_transaction_id, blockchain_id, role)
		SELECT id, blockchain_id, 'deposit' FROM chain_transactions WHERE id IN (?, ?)`, unnamed, posted)
	mustExec(t, f.db, `UPDATE chain_effects SET wallet_id = NULL WHERE id = ?`, unnamedEffect)
	lateEffect := uuid.New()
	targets := []struct {
		name                string
		transaction, effect uuid.UUID
		change              func(tx *gorm.DB) error
	}{
		{"visibility row", f.transactionID, f.ownedEffectID, func(tx *gorm.DB) error {
			return tx.Exec(`INSERT INTO project_chain_transaction_roles (chain_transaction_id, blockchain_id, role)
				VALUES (?, ?, 'deposit')`, f.transactionID, f.blockchainID).Error
		}},
		{"naming", unnamed, unnamedEffect, func(tx *gorm.DB) error {
			return tx.Exec(`UPDATE chain_effects SET wallet_id = deposit.wallet_id FROM deposit_wallets AS deposit
				WHERE chain_effects.id = ? AND deposit.blockchain_id = chain_effects.blockchain_id`,
				unnamedEffect).Error
		}},
		{"late event", posted, lateEffect, func(tx *gorm.DB) error {
			event := uuid.New()
			if err := tx.Exec(`
				INSERT INTO chain_events (id, blockchain_id, block_id, block_position, block_hash,
					chain_transaction_id, event_key, tx_id, event_kind, source, status, finality, allowlist_revision,
					event_time)
				SELECT ?, blockchain_id, inclusion_block_id, inclusion_position, inclusion_block_hash, id,
				       'late-work-race:admitted:' || tx_hash, tx_hash, 'tron_trc20_transfer', 'indexer', 'observed',
				       'provisional', 1, now()
				  FROM chain_transactions WHERE id = ?`, event, posted).Error; err != nil {
				return err
			}
			return tx.Exec(`
				INSERT INTO chain_effects (id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
					wallet_id, address, amount, raw_amount, kind)
				SELECT ?, deposit.blockchain_id, ?, 'deposit:admitted', 0, ?, deposit.wallet_id, deposit.address,
				       2.5::numeric, '2500000', 'balance_delta'
				  FROM deposit_wallets AS deposit WHERE deposit.blockchain_id = ?`,
				lateEffect, event, f.assetID, f.blockchainID).Error
		}},
	}
	ids := []uuid.UUID{targets[0].transaction, targets[1].transaction, targets[2].transaction}
	drainLateWork(t, processor, f)
	for _, target := range targets {
		if lateWorkQueued(t, f.db, target.transaction) || effectPosted(t, f.db, target.effect) {
			t.Fatalf("the %s's transaction stayed queued or posted before its change: the race below proves nothing",
				target.name)
		}
	}

	// A confirmed history, so the plan walks the queue in order, and the pending transfers queued ahead of the three.
	f.bulkTransactions(t, "c1", "confirmed", history)
	f.bulkTransactions(t, "d1", "detected", pending)
	mustExec(t, f.db, `ANALYZE`)
	mustExec(t, f.db, `
		INSERT INTO late_work_transactions (chain_transaction_id, blockchain_id, queued_at)
		SELECT id, blockchain_id, now() - interval '1 hour' FROM chain_transactions
		 WHERE blockchain_id = ? AND state = 'detected'`, f.blockchainID)
	// Queued behind them by a change that gives nothing late, as an event's update does.
	mustExec(t, f.db, `UPDATE chain_events SET updated_at = now() WHERE chain_transaction_id IN ?`, ids)
	mustExec(t, f.db, `ANALYZE`)

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	type outcome struct {
		claimed uuid.UUID
		err     error
		took    time.Duration
	}
	tail := make(chan outcome, 1)
	started := time.Now()
	go func() {
		claimed, err := processor.lateWork(ctx, ctx, f.blockchainID, nil)
		tail <- outcome{claimed, err, time.Since(started)}
	}()
	// Active, so its lock statement has its snapshot: each change commits while the scan walks the pending ones.
	for {
		var active bool
		if err := f.db.Raw(`SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname = current_database()
			AND state = 'active' AND pid <> pg_backend_pid() AND query LIKE '%FROM late_work_transactions AS work%')`).
			Row().Scan(&active); err != nil {
			t.Fatal(err)
		}
		if active {
			break
		}
		if time.Since(started) > 30*time.Second {
			t.Fatal("the idle tail's chunk never started")
		}
		time.Sleep(200 * time.Microsecond)
	}
	time.Sleep(20 * time.Millisecond)
	changed := make(chan error, len(targets))
	for _, target := range targets {
		go func() { changed <- f.db.Transaction(target.change) }()
	}
	done := <-tail
	for range targets {
		if err := <-changed; err != nil {
			t.Fatalf("a change: %v", err)
		}
	}
	if done.err != nil && !errors.Is(done.err, ErrNoTransaction) {
		t.Fatalf("the idle tail: %v", done.err)
	}
	t.Logf("the idle tail claimed %s in %s", done.claimed, done.took.Round(time.Millisecond))
	var dropped []string
	for _, target := range targets {
		if !lateWorkQueued(t, f.db, target.transaction) && !effectPosted(t, f.db, target.effect) {
			dropped = append(dropped, target.name)
		}
	}
	if len(dropped) > 0 {
		t.Fatalf("each of %v committed while the idle tail locked its chunk was dropped with its row: the customer's "+
			"effect never posts", dropped)
	}
	// One change at least was committed before its row's lock and read by the tail: the window was hit.
	if !slices.Contains(ids, done.claimed) {
		t.Fatalf("the idle tail claimed %s, none of the three: no change landed inside its chunk", done.claimed)
	}
	// The eventless bulk is no network's: gone, the next runs read only the three.
	mustExec(t, f.db, `DELETE FROM chain_transactions WHERE blockchain_id = ? AND tx_hash ~ '^0x(c1|d1)'`,
		f.blockchainID)
	drainLateWork(t, processor, f)
	for _, target := range targets {
		if !effectPosted(t, f.db, target.effect) {
			t.Errorf("the %s's effect %s never posted", target.name, target.effect)
		}
	}
}

// A transaction the chunk's lock found reverted and its read finds detected again stays queued: the custody check
// reads every transaction still confirming from the queue.
func TestATransactionDetectedAgainBetweenTheChunksLockAndItsReadStaysQueued(t *testing.T) {
	t.Parallel()
	f := seedConfirmedTransactionWithoutVisibility(t)
	processor, err := NewProcessor(f.db, "late-work-redetected")
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, f.db, `
		UPDATE chain_transactions
		   SET state = 'reverted', inclusion_block_id = NULL, inclusion_position = NULL, inclusion_block_hash = NULL,
		       current_confirmation_count = 0, remaining_confirmation_count = required_confirmation_count,
		       progress_percent = 0, required_position = NULL, processed_position = NULL, confirmed_at = NULL,
		       reverted_at = now(), scanner_stale = true, scanner_lag = NULL, updated_at = now()
		 WHERE id = ?`, f.transactionID)
	if !lateWorkQueued(t, f.db, f.transactionID) {
		t.Fatal("the reverted transaction is not queued")
	}
	// Seen again once the chunk is locked, before its read: the change touches no queue row, so nothing waits.
	var detected sync.Once
	if err := f.db.Callback().Row().Before("gorm:row").Register("late-work-redetected", func(db *gorm.DB) {
		if !strings.Contains(db.Statement.SQL.String(), "WITH picked AS MATERIALIZED") {
			return
		}
		detected.Do(func() {
			mustExec(t, f.db, `UPDATE chain_transactions SET state = 'detected', reverted_at = NULL, updated_at = now()
				WHERE id = ?`, f.transactionID)
		})
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := processor.lateWork(t.Context(), t.Context(), f.blockchainID, nil); !errors.Is(err, ErrNoTransaction) {
		t.Fatalf("the idle tail = %v, want nothing to claim", err)
	}
	var state string
	err = f.db.Raw(`SELECT state FROM chain_transactions WHERE id = ?`, f.transactionID).Row().Scan(&state)
	if err != nil || state != "detected" {
		t.Fatalf("state = %q (%v): the change never ran between the chunk's statements", state, err)
	}
	if !lateWorkQueued(t, f.db, f.transactionID) {
		t.Fatal("the idle tail dropped a transaction that is confirming again: the custody check no longer waits for it")
	}
}

// R24-M11: on statistics taken while the network held one transaction, the queue's key check, keyed on the
// transaction and its network, read every transaction of the network per queued row: a burst queued in one statement,
// as a gate or the tracked-address pass queues one, went quadratic.
func TestABurstQueuedOnStatisticsFromAOneTransactionNetworkReadsEachTransactionOnce(t *testing.T) {
	t.Parallel()
	const burst = 10_000
	f := seedConfirmedTransactionWithoutVisibility(t)
	mustExec(t, f.db, `ANALYZE`)
	mustExec(t, f.db, `ALTER TABLE chain_transactions SET (autovacuum_enabled = false)`)
	f.bulkTransactions(t, "b1", "detected", burst)
	read := rowsRead(t, f.db, func(tx *gorm.DB) error {
		return tx.Exec(`
			INSERT INTO late_work_transactions (chain_transaction_id, blockchain_id)
			SELECT id, blockchain_id FROM chain_transactions WHERE blockchain_id = ? AND state = 'detected'`,
			f.blockchainID).Error
	}, "chain_transactions")
	// The burst's own read, then one key check each.
	if read > 3*burst {
		t.Fatalf("queueing %d transactions read %d transaction rows, want at most %d: each key check reads the "+
			"network's whole history", burst, read, 3*burst)
	}
	t.Logf("queueing %d transactions on statistics from one read %d transaction rows", burst, read)
}

// Migration 123's key swap also locks chain_transactions exclusively. A write locks its transaction and then queues
// it; the idle tail reads its queue and then the transactions: a job that holds one table while it waits for the
// other deadlocks against one of them (as first written it lost to a write, 40P01, leaving 123 dirty).
func TestTheQueueKeyMigrationNeverDeadlocksAgainstRunningLanes(t *testing.T) {
	t.Parallel()
	f := seedConfirmedTransactionWithoutVisibility(t)
	restoreCompositeQueueKey(t, f.db)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	write, tail, job := dedicatedConnection(t, f.db), dedicatedConnection(t, f.db), dedicatedConnection(t, f.db)
	exec := func(conn *sql.Conn, query string, args ...any) error {
		_, err := conn.ExecContext(ctx, query, args...)
		return err
	}
	for _, step := range []error{
		exec(write, `BEGIN`),
		exec(write, `UPDATE chain_transactions SET updated_at = now() WHERE id = $1`, f.transactionID),
		exec(tail, `BEGIN`),
		exec(tail, `SELECT count(*) FROM late_work_transactions`),
	} {
		if step != nil {
			t.Fatal(step)
		}
	}
	migration, applied := queueKeyMigration(t), make(chan error, 1)
	go func() { applied <- exec(job, migration) }()
	// Its guard's text: pg_stat_activity keeps only the first kilobyte of the file.
	awaitActive(t, f.db, "this migration must run as fiatless_schema_owner")
	time.Sleep(100 * time.Millisecond)
	// Each lane takes the table it lacks while the job waits, then commits.
	lanes := make(chan error, 2)
	go func() {
		lanes <- errors.Join(exec(write, `UPDATE chain_events SET updated_at = now() WHERE chain_transaction_id = $1`,
			f.transactionID), exec(write, `COMMIT`))
	}()
	go func() {
		lanes <- errors.Join(exec(tail, `SELECT count(*) FROM chain_transactions WHERE id = $1`, f.transactionID),
			exec(tail, `COMMIT`))
	}()
	for range 2 {
		if err := <-lanes; err != nil {
			t.Errorf("a lane lost to the migration: %v", err)
		}
	}
	if err := <-applied; err != nil {
		_ = exec(job, `ROLLBACK`)
		t.Fatalf("the migration lost to a lane: %v", err)
	}
	if got := queueKey(t, f.db); got != "FOREIGN KEY (chain_transaction_id) REFERENCES chain_transactions(id) ON DELETE CASCADE" {
		t.Fatalf("the queue's key = %s, want the transaction's own", got)
	}
}

// A lane that keeps a table in use for the job's whole wait: it refuses, naming the next step, and nothing applies.
func TestTheQueueKeyMigrationRefusesWhileATableStaysInUse(t *testing.T) {
	t.Parallel()
	f := seedConfirmedTransactionWithoutVisibility(t)
	restoreCompositeQueueKey(t, f.db)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	hold, job := dedicatedConnection(t, f.db), dedicatedConnection(t, f.db)
	if _, err := hold.ExecContext(ctx, `BEGIN; SELECT count(*) FROM chain_transactions`); err != nil {
		t.Fatal(err)
	}
	// The file with its 30 s wait cut to 1 s; a changed wait no longer matches and fails here.
	const wait = "interval '30 seconds'"
	migration := queueKeyMigration(t)
	if n := strings.Count(migration, wait); n != 1 {
		t.Fatalf("migration 123 names %q %d times, want its one wait", wait, n)
	}
	started := time.Now()
	_, err := job.ExecContext(ctx, strings.Replace(migration, wait, "interval '1 second'", 1))
	took := time.Since(started)
	_, _ = job.ExecContext(ctx, `ROLLBACK`)
	_, _ = hold.ExecContext(ctx, `ROLLBACK`)
	var refusal *pgconn.PgError
	if !errors.As(err, &refusal) || refusal.Code != "55P03" || !strings.Contains(refusal.Message, "stayed in use") ||
		!strings.Contains(refusal.Hint, "force 122") {
		t.Fatalf("the migration answered %v after %s, want 55P03 naming the tables in use and the next step", err, took)
	}
	if took < time.Second {
		t.Fatalf("the migration refused after %s, before its wait", took)
	}
	if got := queueKey(t, f.db); got != compositeQueueKey {
		t.Fatalf("the refused migration left the queue's key %s, want migration 120's", got)
	}
}

// Migration 120's key, as a database at version 122 holds it.
const compositeQueueKey = "FOREIGN KEY (chain_transaction_id, blockchain_id) REFERENCES chain_transactions(id, " +
	"blockchain_id) ON DELETE CASCADE"

func restoreCompositeQueueKey(t *testing.T, db *gorm.DB) {
	t.Helper()
	mustExec(t, db, `ALTER TABLE late_work_transactions DROP CONSTRAINT fk_late_work_transactions_transaction,
		ADD CONSTRAINT fk_late_work_transactions_transaction `+compositeQueueKey)
}

func queueKey(t *testing.T, db *gorm.DB) string {
	t.Helper()
	var definition string
	if err := db.Raw(`SELECT pg_get_constraintdef(oid) FROM pg_constraint
		WHERE conname = 'fk_late_work_transactions_transaction'`).Row().Scan(&definition); err != nil {
		t.Fatal(err)
	}
	return definition
}

// Migration 123 as the migrate job runs it: the whole file, in its own transaction.
func queueKeyMigration(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(testutil.MigrationsDir(t),
		"123_the_late_work_queue_checks_its_transaction_by_key.up.sql"))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func dedicatedConnection(t *testing.T, db *gorm.DB) *sql.Conn {
	t.Helper()
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	conn, err := pool.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// Returns once another session of this database runs a statement containing text.
func awaitActive(t *testing.T, db *gorm.DB, text string) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		var active bool
		if err := db.Raw(`SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname = current_database()
			AND state = 'active' AND pid <> pg_backend_pid() AND strpos(query, ?) > 0)`, text).
			Row().Scan(&active); err != nil {
			t.Fatal(err)
		}
		if active {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no session ran %q", text)
		}
	}
}

// Pending transfers queued two hours ago, then confirmed ones with nothing late an hour ago, alone in the queue, on
// statistics from a one-transaction network.
func queueBehindPending(t *testing.T, f lateLinkFixture, prefix string, pending, confirmed int) {
	t.Helper()
	mustExec(t, f.db, `ANALYZE`)
	for _, table := range []string{"chain_transactions", "late_work_transactions"} {
		mustExec(t, f.db, `ALTER TABLE `+table+` SET (autovacuum_enabled = false)`)
	}
	mustExec(t, f.db, `DELETE FROM late_work_transactions WHERE blockchain_id = ?`, f.blockchainID)
	f.bulkTransactions(t, "d"+prefix, "detected", pending)
	f.bulkTransactions(t, "c"+prefix, "confirmed", confirmed)
	mustExec(t, f.db, `
		INSERT INTO late_work_transactions (chain_transaction_id, blockchain_id, queued_at)
		SELECT id, blockchain_id, now() - CASE state WHEN 'detected' THEN interval '2 hours' ELSE interval '1 hour' END
		  FROM chain_transactions WHERE blockchain_id = ? AND tx_hash ~ ?`, f.blockchainID, "^0x[dc]"+prefix)
}

// The next stage: on the same statistics the idle tail joined a queued row to its transaction on the transaction and
// its network, planned as a scan of the network's transactions per queued row, so a chunk queued behind a dust storm's
// pending transfers never finished (over 60 s at 100,000 of each). It looks the transaction up by its key. Each chunk
// then still walked every pending row ahead of it: 6.3 s behind 1,000,000, so no 4 s EVM run drained anything. A chunk
// reads one window after where the walk stopped, whatever waits ahead.
func TestTheIdleTailReadsEachQueuedTransactionOnceOnStatisticsFromAOneTransactionNetwork(t *testing.T) {
	t.Parallel()
	const pending, confirmed, chunk = 5 * lateWorkWindow, 5_000, 64
	f := seedConfirmedTransactionWithoutVisibility(t)
	queueBehindPending(t, f, "2", pending, confirmed)
	// As the worker runs, on the generic plans a cached statement may take after five runs, and on the session that
	// wrote the queue (the base's chunk read scanned the whole queue there in three runs of four).
	for _, plans := range []string{"", " plan_cache_mode=force_generic_plan", "owner"} {
		db := f.db
		if plans != "owner" {
			var err error
			if db, err = gorm.Open(postgres.Open(testutil.PostgresRoleDSN(t, f.db, testutil.PostgresRuntimeRole)+plans),
				&gorm.Config{}); err != nil {
				t.Fatal(err)
			}
		}
		var from lateWorkPosition
		var total, most int64
		locked, windows := 0, 0
		for locked == 0 {
			var window lateWorkWindowRead
			read := rowsRead(t, db, func(tx *gorm.DB) error {
				chunked, got, err := lockLateWork(tx, f.blockchainID, from, nil, chunk)
				if window = got; err != nil || len(chunked) == 0 {
					return err
				}
				locked = len(chunked)
				var rows []lateWorkRow
				return tx.Raw(lateWorkSQL, f.blockchainID, skipArray(chunked), f.blockchainID, false).Scan(&rows).Error
			}, "chain_transactions", "late_work_transactions")
			windows, total, most, from = windows+1, total+read, max(most, read), window.last()
			if locked == 0 && (window.Rows < lateWorkWindow || windows > pending/lateWorkWindow) {
				t.Fatalf("%q: window %d of %d rows locked nothing: the walk never reaches the confirmed transactions",
					plans, windows, window.Rows)
			}
		}
		if pool, err := db.DB(); err == nil && plans != "owner" {
			_ = pool.Close()
		}
		if locked != chunk {
			t.Fatalf("%q: the lock statement locked %d of the confirmed transactions, want a chunk of %d", plans,
				locked, chunk)
		}
		// A window's queue rows and their transactions, then the chunk's a few times.
		if bound := int64(3*lateWorkWindow + 6*chunk); most > bound {
			t.Fatalf("%q: a chunk behind %d pending transfers read %d queue and transaction rows, want at most %d: it "+
				"walks the pending backlog, not a window", plans, pending, most, bound)
		}
		// Each window's queue rows twice and their transactions once over the walk.
		if bound := int64(3*(pending+lateWorkWindow) + 6*chunk); total > bound {
			t.Fatalf("%q: %d windows behind %d pending transfers read %d rows, want at most %d", plans, windows,
				pending, total, bound)
		}
		t.Logf("%q: %d windows behind %d pending transfers read %d rows, at most %d in one", plans, windows, pending,
			total, most)
	}
}

// A claim reads its window again: the rest of a full chunk still waits, so one drain posts each transaction in it even
// with the queue's end right behind them.
func TestADrainPostsEveryTransactionOfAChunkItClaimedFrom(t *testing.T) {
	t.Parallel()
	f := seedConfirmedTransactionWithoutVisibility(t)
	processor, err := NewProcessor(f.db, "late-work-claim-window")
	if err != nil {
		t.Fatal(err)
	}
	drainLateWork(t, processor, f)
	first, firstEffect := f.confirmedCopy(t, "6a")
	second, secondEffect := f.confirmedCopy(t, "6b")
	// Queued last by its event, with nothing late.
	f.confirmedCopy(t, "6c")
	// Visible now, each in its own statement: late work in the order queued.
	for _, transaction := range []uuid.UUID{first, second} {
		mustExec(t, f.db, `INSERT INTO project_chain_transaction_roles (chain_transaction_id, blockchain_id, role)
			SELECT id, blockchain_id, 'deposit' FROM chain_transactions WHERE id = ?`, transaction)
	}
	processor.lateChunk.Store(2)
	drainLateWork(t, processor, f)
	for name, effect := range map[string]uuid.UUID{"first": firstEffect, "second": secondEffect} {
		if !effectPosted(t, f.db, effect) {
			t.Errorf("the drain left the %s transaction's effect unposted: the walk passed it with the claim", name)
		}
	}
}

// The walk outlives a run: each chunk starts where the last one stopped, so the confirmed transactions behind a backlog
// longer than any run reads are dropped, and the walk starts again from the queue's start once it reaches the end.
func TestTheIdleTailResumesItsWalkWhereTheLastChunkStopped(t *testing.T) {
	t.Parallel()
	const pending, confirmed = 3 * lateWorkWindow, 300
	f := seedConfirmedTransactionWithoutVisibility(t)
	queueBehindPending(t, f, "4", pending, confirmed)
	processor, err := NewProcessor(f.db, "late-work-resume")
	if err != nil {
		t.Fatal(err)
	}
	left := func() (queued int64) {
		t.Helper()
		if err := f.db.Raw(`SELECT count(*) FROM late_work_transactions AS work JOIN chain_transactions AS late
			ON late.id = work.chain_transaction_id WHERE late.tx_hash ~ '^0xc4'`).Row().Scan(&queued); err != nil {
			t.Fatal(err)
		}
		return queued
	}
	var passed []uuid.UUID
	for chunks := 1; ; chunks++ {
		// The confirmed transactions in one chunk, however long the last one took.
		processor.lateChunk.Store(lateWorkMaximum)
		claimed, end, err := processor.lateWorkChunk(t.Context(), f.blockchainID, &passed)
		if err != nil || claimed != uuid.Nil {
			t.Fatalf("chunk %d = %s, %v; want nothing to claim", chunks, claimed, err)
		}
		if end {
			if queued := left(); queued != 0 || chunks != pending/lateWorkWindow+1 {
				t.Fatalf("the walk ended after %d chunks with %d confirmed transactions queued, want none after %d",
					chunks, queued, pending/lateWorkWindow+1)
			}
			break
		}
		if chunks > pending/lateWorkWindow+1 {
			t.Fatalf("%d chunks behind %d pending transfers and the walk goes on: each starts at the queue's start",
				chunks, pending)
		}
	}
	if from := processor.lateWorkFrom(f.blockchainID); from != (lateWorkPosition{}) {
		t.Fatalf("the walk ended at %+v, want it back at the queue's start", from)
	}
}

// The same statistics for the tracked-address pass: it joined each debit's event and transaction on the network too,
// planned as every event of the network merged with every confirmed transaction, then each against every debit (4
// million rows read for 2,000 debits). It reads each debit's event and transaction by key.
func TestTheTrackedAddressPassReadsEachDebitOnceOnStatisticsFromAOneTransactionNetwork(t *testing.T) {
	t.Parallel()
	const debits = 2_000
	f := seedConfirmedTransactionWithoutVisibility(t)
	mustExec(t, f.db, `ANALYZE`)
	for _, table := range []string{"chain_transactions", "chain_events", "chain_effects"} {
		mustExec(t, f.db, `ALTER TABLE `+table+` SET (autovacuum_enabled = false)`)
	}
	// Confirmed moves out of an address of ours, each one debit nobody posted.
	f.bulkTransactions(t, "c3", "confirmed", debits)
	mustExec(t, f.db, `
		INSERT INTO chain_events (id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id,
			event_key, tx_id, event_kind, source, status, finality, allowlist_revision, event_time)
		SELECT gen_random_uuid(), moved.blockchain_id, template.block_id, template.block_position, template.block_hash,
		       moved.id, 'moved:' || moved.tx_hash, moved.tx_hash, template.event_kind, template.source, template.status,
		       template.finality, template.allowlist_revision, template.event_time
		  FROM chain_transactions AS moved
		 CROSS JOIN (SELECT * FROM chain_events WHERE chain_transaction_id = ? LIMIT 1) AS template
		 WHERE moved.blockchain_id = ? AND moved.tx_hash ~ '^0xc3'`, f.transactionID, f.blockchainID)
	mustExec(t, f.db, `
		INSERT INTO chain_effects (id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, wallet_id,
			address, amount, raw_amount, kind)
		SELECT gen_random_uuid(), event.blockchain_id, event.id, 'moved:debit', 0, ?, NULL, 'tracked-mover',
		       -0.000001, '-1', 'balance_delta'
		  FROM chain_events AS event WHERE event.blockchain_id = ? AND event.event_key LIKE 'moved:%'`,
		f.assetID, f.blockchainID)
	mustExec(t, f.db, `INSERT INTO late_work_addresses (blockchain_id, chain_asset_id, address) VALUES (?, ?, ?)`,
		f.blockchainID, f.assetID, "tracked-mover")
	read := rowsRead(t, f.db, func(tx *gorm.DB) error {
		processor, err := NewProcessor(tx, "tracked-pass")
		if err != nil {
			return err
		}
		_, err = processor.queueTrackedAddresses(t.Context(), f.blockchainID)
		return err
	}, "chain_transactions", "chain_events", "chain_effects")
	var queued int64
	if err := f.db.Raw(`SELECT count(*) FROM late_work_transactions AS work JOIN chain_transactions AS moved
		ON moved.id = work.chain_transaction_id WHERE moved.tx_hash ~ '^0xc3'`).Row().Scan(&queued); err != nil ||
		queued != debits {
		t.Fatalf("the pass queued %d of the %d moves (%v), want each", queued, debits, err)
	}
	// Each debit, its event and its transaction a few times over.
	if most := int64(10 * debits); read > most {
		t.Fatalf("the tracked-address pass over %d debits read %d transaction, event and effect rows, want at most %d: "+
			"each debit is joined to the network's whole history", debits, read, most)
	}
	t.Logf("the tracked-address pass over %d debits read %d transaction, event and effect rows", debits, read)
}

// rows copies of the fixture's transaction in state, detected or confirmed, hashed 0x<prefix><n>.
func (f lateLinkFixture) bulkTransactions(t *testing.T, prefix, state string, rows int) {
	t.Helper()
	mustExec(t, f.db, `
		INSERT INTO chain_transactions (id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position,
			inclusion_block_hash, state, succeeded, effective_policy_id, effective_policy_version,
			confirmation_mode, required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, confirmed_at, confirmation_calculated_at,
			scanner_stale, processed_position, scanner_lag, created_at, updated_at)
		SELECT gen_random_uuid(), x.blockchain_id, '0x' || ? || lpad(to_hex(n), 62, '0'), x.inclusion_block_id,
		       x.inclusion_position, x.inclusion_block_hash, ?, true, x.effective_policy_id,
		       x.effective_policy_version, x.confirmation_mode, x.required_confirmation_count,
		       CASE WHEN ? = 'confirmed' THEN x.required_confirmation_count ELSE 0 END,
		       CASE WHEN ? = 'confirmed' THEN 0 ELSE x.required_confirmation_count END,
		       CASE WHEN ? = 'confirmed' THEN 100 ELSE 0 END,
		       CASE WHEN ? = 'confirmed' THEN now() END, now(), false, NULL, 0, now(), now()
		  FROM chain_transactions AS x, generate_series(1, ?) AS n WHERE x.id = ?`,
		prefix, state, state, state, state, state, rows, f.transactionID)
}

// The rows of relations run reads, counted in its own transaction from a baseline taken there: the counters also hold
// this backend's earlier reads not yet flushed.
func rowsRead(t *testing.T, db *gorm.DB, run func(tx *gorm.DB) error, relations ...string) int64 {
	t.Helper()
	const reads = `SELECT COALESCE(sum(seq_tup_read + COALESCE(idx_tup_fetch, 0)), 0) FROM pg_stat_xact_user_tables
		WHERE relname IN ?`
	var baseline, read int64
	if err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Raw(reads, relations).Row().Scan(&baseline); err != nil {
			return err
		}
		if err := run(tx); err != nil {
			return err
		}
		return tx.Raw(reads, relations).Row().Scan(&read)
	}); err != nil {
		t.Fatal(err)
	}
	return read - baseline
}

// A confirmed copy of the fixture's transaction, its event and both effects; returns it and its customer's effect.
func (f lateLinkFixture) confirmedCopy(t *testing.T, digit string) (uuid.UUID, uuid.UUID) {
	t.Helper()
	transaction, event, effect := uuid.New(), uuid.New(), uuid.New()
	hash := "0x" + strings.Repeat(digit, 32)
	mustExec(t, f.db, `
		INSERT INTO chain_transactions (id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position,
			inclusion_block_hash, state, succeeded, effective_policy_id, effective_policy_version, confirmation_mode,
			required_confirmation_count, current_confirmation_count, remaining_confirmation_count, progress_percent,
			confirmed_at, confirmation_calculated_at, scanner_stale, processed_position, scanner_lag, created_at,
			updated_at)
		SELECT ?, blockchain_id, ?, inclusion_block_id, inclusion_position, inclusion_block_hash, 'detected', true,
		       effective_policy_id, effective_policy_version, confirmation_mode, required_confirmation_count, 0,
		       required_confirmation_count, 0, NULL, now(), false, processed_position, 0, now(), now()
		  FROM chain_transactions WHERE id = ?`, transaction, hash, f.transactionID)
	// Confirmed by an update, as the fixture's: only a state transition gives it a canonicality generation.
	mustExec(t, f.db, `
		UPDATE chain_transactions SET state = 'confirmed', confirmed_at = now(),
		       current_confirmation_count = required_confirmation_count, remaining_confirmation_count = 0,
		       progress_percent = 100, updated_at = now()
		 WHERE id = ?`, transaction)
	mustExec(t, f.db, `
		INSERT INTO chain_events (id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id,
			event_key, tx_id, event_kind, source, status, finality, allowlist_revision, event_time)
		SELECT ?, blockchain_id, block_id, block_position, block_hash, ?, 'tron:' || ? || ':transfer', ?, event_kind,
		       source, status, finality, allowlist_revision, event_time
		  FROM chain_events WHERE chain_transaction_id = ?`, event, transaction, hash, hash, f.transactionID)
	mustExec(t, f.db, `
		INSERT INTO chain_effects (id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, wallet_id,
			address, amount, raw_amount, kind)
		SELECT CASE WHEN effect.id = ? THEN ?::uuid ELSE gen_random_uuid() END, effect.blockchain_id, ?,
		       effect.effect_key, effect.effect_index, effect.chain_asset_id, effect.wallet_id, effect.address,
		       effect.amount, effect.raw_amount, effect.kind
		  FROM chain_effects AS effect JOIN chain_events AS source ON source.id = effect.event_id
		 WHERE source.chain_transaction_id = ?`, f.ownedEffectID, effect, event, f.transactionID)
	return transaction, effect
}
