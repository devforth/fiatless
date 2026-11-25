package evmsweep

import (
	"context"
	"crypto/md5"
	"fmt"
	"testing"
	"time"

	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A young network's statistics: taken over the fixture's one wallet, kept while count more arrive. Wallets are enrolled
// before the session's cutoff and request the fixture's native asset; ids and addresses are unique by their number.
func youngTronNetwork(t *testing.T, count int) *tronSweepFixture {
	t.Helper()
	f := newTronSweepFixture(t)
	testutil.MustExec(t, f.db, `ANALYZE`)
	for _, table := range []string{"wallets", "deposit_wallets", "deposit_wallet_requested_assets", "evm_sweep_items"} {
		testutil.MustExec(t, f.db, `ALTER TABLE `+table+` SET (autovacuum_enabled = false)`)
	}
	f.seedTronWallets(t, 1, count)
	return f
}

func (f *tronSweepFixture) seedTronWallets(t *testing.T, first, count int) {
	t.Helper()
	last := first + count - 1
	testutil.MustExec(t, f.db, `
		INSERT INTO wallets (id, address, meta_id, "index", derivation_path, created_at, updated_at)
		SELECT md5('scale-wallet' || i)::uuid, 'T' || translate(lpad(i::text, 12, 'x'), '0', 'A') || repeat('z', 21),
		       ?, 1000 + i, 'm/44''/195''/0''/0/' || (1000 + i), now() - interval '3 minutes', now() - interval '3 minutes'
		  FROM generate_series(?::int, ?::int) AS i`, f.metaID, first, last)
	testutil.MustExec(t, f.db, `
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id, requested_address_type, actual_address_type, address, status,
			history_sync_status, history_sync_completed_at, max_attempts, next_attempt_at, requested_by, completed_at,
			created_at, updated_at)
		SELECT md5('scale-deposit' || i)::uuid, ?, md5('scale-wallet' || i)::uuid, 'scale-' || i, 'tron_base58check',
		       'tron_base58check', 'T' || translate(lpad(i::text, 12, 'x'), '0', 'A') || repeat('z', 21), 'active',
		       'completed', now() - interval '2 minutes', 10, NULL, 'scale-test', now() - interval '2 minutes',
		       now() - interval '3 minutes', now() - interval '2 minutes'
		  FROM generate_series(?::int, ?::int) AS i`, f.blockchainID, first, last)
	testutil.MustExec(t, f.db, `
		INSERT INTO deposit_wallet_requested_assets (deposit_wallet_id, blockchain_id, chain_asset_id,
			allowlist_revision, created_at)
		SELECT md5('scale-deposit' || i)::uuid, ?, ?, 1, now() - interval '3 minutes'
		  FROM generate_series(?::int, ?::int) AS i`, f.blockchainID, f.nativeAsset, first, last)
}

// The session's queued items for wallets first..last, under the ids planning derives, written past the triggers:
// every one is queued and holds nothing, so each check would pass; the write under test is the next one.
func (f *tronSweepFixture) enrollTronWallets(t *testing.T, sessionID uuid.UUID, first, last int) {
	t.Helper()
	ids := make([]uuid.UUID, 0, last-first+1)
	for i := first; i <= last; i++ {
		deposit := md5.Sum([]byte(fmt.Sprintf("scale-deposit%d", i)))
		ids = append(ids, uuid.NewSHA1(sessionID, deposit[:]))
	}
	testutil.WithTriggersDisabled(t, f.db, "evm_sweep_items", func(tx *gorm.DB) {
		if err := tx.Exec(`
			INSERT INTO evm_sweep_items (id, session_id, blockchain_id, chain_asset_id, deposit_wallet_id, source_address,
				derivation_path, status, created_at, updated_at)
			SELECT derived.id, ?, ?, ?, md5('scale-deposit' || numbered.i)::uuid,
			       'T' || translate(lpad(numbered.i::text, 12, 'x'), '0', 'A') || repeat('z', 21),
			       'm/44''/195''/0''/0/' || (1000 + numbered.i), 'queued', now(), now()
			  FROM unnest(?::uuid[]) WITH ORDINALITY AS derived(id, n)
			 CROSS JOIN LATERAL (SELECT (?::int - 1 + derived.n)::int AS i) AS numbered`,
			sessionID, f.blockchainID, f.nativeAsset, uuidArray(ids), first).Error; err != nil {
			t.Fatalf("enroll the session's items: %v", err)
		}
	})
}

// Rows this transaction has read from table so far: its sequential and bitmap reads, and its indexes' entries.
func rowsRead(t *testing.T, tx *gorm.DB, table string) int64 {
	t.Helper()
	var read int64
	if err := tx.Raw(`
		SELECT pg_stat_get_xact_tuples_returned(?::regclass) + pg_stat_get_xact_tuples_fetched(?::regclass)
		     + COALESCE((SELECT sum(pg_stat_get_xact_tuples_returned(entry.indexrelid))
		                   FROM pg_index AS entry WHERE entry.indrelid = ?::regclass), 0)`,
		table, table, table).Row().Scan(&read); err != nil {
		t.Fatal(err)
	}
	return read
}

func (f *tronSweepFixture) queuedSession(t *testing.T) uuid.UUID {
	t.Helper()
	if err := f.worker.QueueSessions(context.Background()); err != nil {
		t.Fatalf("queue sessions: %v", err)
	}
	return uuid.MustParse(f.text(t, `SELECT id::text FROM evm_sweep_sessions
		WHERE blockchain_id = ? AND chain_asset_id = ? AND completed_at IS NULL`, f.blockchainID, f.nativeAsset))
}

const sessionScaleWallets = 5000

// A write to one item of a large session checks that item, and its key check reads the wallet by key, on a young
// network's statistics: the session-wide checks read the session per row, and the network's index read every wallet.
func TestAWriteToOneSweepItemReadsThatItemOnly(t *testing.T) {
	t.Parallel()
	f := youngTronNetwork(t, sessionScaleWallets+11)
	sessionID := f.queuedSession(t)
	f.enrollTronWallets(t, sessionID, 1, sessionScaleWallets)
	err := f.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`SET CONSTRAINTS ALL IMMEDIATE`).Error; err != nil {
			return err
		}
		insert := `
			INSERT INTO evm_sweep_items (id, session_id, blockchain_id, chain_asset_id, deposit_wallet_id, source_address,
				derivation_path, status, created_at, updated_at)
			SELECT md5('scale-item' || i)::uuid, ?, ?, ?, md5('scale-deposit' || i)::uuid,
			       'T' || translate(lpad(i::text, 12, 'x'), '0', 'A') || repeat('z', 21),
			       'm/44''/195''/0''/0/' || (1000 + i), 'queued', now(), now()
			  FROM generate_series(?::int, ?::int) AS i`
		// Ten first: the key check's plan is cached generic past five.
		for i := sessionScaleWallets + 1; i <= sessionScaleWallets+10; i++ {
			if err := tx.Exec(insert, sessionID, f.blockchainID, f.nativeAsset, i, i).Error; err != nil {
				return err
			}
		}
		items, wallets := rowsRead(t, tx, "evm_sweep_items"), rowsRead(t, tx, "deposit_wallets")
		if err := tx.Exec(insert, sessionID, f.blockchainID, f.nativeAsset, sessionScaleWallets+11,
			sessionScaleWallets+11).Error; err != nil {
			return err
		}
		itemsRead, walletsRead := rowsRead(t, tx, "evm_sweep_items")-items, rowsRead(t, tx, "deposit_wallets")-wallets
		if itemsRead > 20 || walletsRead > 5 {
			t.Errorf("one item written into a session of %d read %d items and %d wallets, want its own",
				sessionScaleWallets, itemsRead, walletsRead)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("write an item: %v", err)
	}
}

// Every page of a session planned from empty reads its own page, its commit's checks included, however many items the
// session holds by then: plans a connection cached while the items were few read them all again as they grew.
func TestEveryPlanningPageReadsItsOwnPageAsTheSessionGrows(t *testing.T) {
	t.Parallel()
	f := youngTronNetwork(t, sessionScaleWallets)
	sessionID := f.queuedSession(t)
	policies := tronSweepPolicies(t)
	ctx := context.Background()
	page := TronSweepTaskConfig{}.WorkerConfig().PlanningPageSize
	tables := []string{"evm_sweep_items", "deposit_wallets", "wallets", "deposit_wallet_requested_assets"}
	for number, completed := 0, false; !completed; number++ {
		if number > sessionScaleWallets/page+1 {
			t.Fatalf("planning %d wallets took more than %d pages", sessionScaleWallets, number)
		}
		err := f.db.Transaction(func(tx *gorm.DB) error {
			store, err := NewStore(tx, policies)
			if err != nil {
				return err
			}
			lease, err := store.ClaimPlanningForNetworks(ctx, "scale-planner", time.Minute, []uuid.UUID{f.blockchainID})
			if err != nil || lease == nil {
				t.Fatalf("claim page %d: %v %v", number, lease, err)
			}
			before := map[string]int64{}
			for _, table := range tables {
				before[table] = rowsRead(t, tx, table)
			}
			result, err := store.AdvancePlanningPage(ctx, *lease, page)
			if err != nil {
				return err
			}
			// What the commit runs: the page's deferred checks.
			if err := tx.Exec(`SET CONSTRAINTS ALL IMMEDIATE`).Error; err != nil {
				return err
			}
			for _, table := range tables {
				limit := int64(6 * page)
				// The last page plans the session: its status changes, so the session's own checks read it once.
				if result.Completed && table == "evm_sweep_items" {
					limit += sessionScaleWallets
				}
				if read := rowsRead(t, tx, table) - before[table]; read > limit {
					t.Errorf("page %d of %d wallets read %d rows of %s", number, sessionScaleWallets, read, table)
				}
			}
			completed = result.Completed
			return tx.Exec(`UPDATE evm_sweep_sessions SET lease_expires_at = lease_acquired_at + INTERVAL '1 microsecond'
				WHERE id = ? AND status = 'planning'`, sessionID).Error
		})
		if err != nil {
			t.Fatalf("page %d: %v", number, err)
		}
	}
	if got := f.scalar(t, `SELECT count(*) FROM evm_sweep_items WHERE session_id = ?`, sessionID); got !=
		sessionScaleWallets+1 {
		t.Fatalf("the session holds %d items, want every wallet's %d", got, sessionScaleWallets+1)
	}
}

// A planning page and a reservation window read their page and their window, not the network's wallets or the
// session's items, on a young network's statistics. The session already holds every wallet, as a page planned again
// after a lost lease finds it.
func TestAPlanningPageAndAWindowReadTheirOwnRowsOnly(t *testing.T) {
	t.Parallel()
	f := youngTronNetwork(t, sessionScaleWallets)
	sessionID := f.queuedSession(t)
	f.enrollTronWallets(t, sessionID, 1, sessionScaleWallets)
	policies := tronSweepPolicies(t)
	ctx := context.Background()
	page := TronSweepTaskConfig{}.WorkerConfig().PlanningPageSize
	pageReads := func(label string, cursorAt int) {
		t.Helper()
		err := f.db.Transaction(func(tx *gorm.DB) error {
			store, err := NewStore(tx, policies)
			if err != nil {
				return err
			}
			lease, err := store.ClaimPlanningForNetworks(ctx, "scale-planner", time.Minute, []uuid.UUID{f.blockchainID})
			if err != nil || lease == nil {
				t.Fatalf("claim: %v %v", lease, err)
			}
			if cursorAt > 0 {
				if err := tx.Exec(`UPDATE evm_sweep_sessions SET planning_cursor = md5('scale-deposit' || ?::int)::uuid
					WHERE id = ?`, cursorAt, sessionID).Error; err != nil {
					return err
				}
			}
			before := map[string]int64{}
			for _, table := range []string{"deposit_wallets", "wallets", "deposit_wallet_requested_assets",
				"evm_sweep_items"} {
				before[table] = rowsRead(t, tx, table)
			}
			if _, err := store.AdvancePlanningPage(ctx, *lease, page); err != nil {
				return err
			}
			for table, was := range before {
				if read := rowsRead(t, tx, table) - was; read > int64(6*page) {
					t.Errorf("%s: one planning page of %d read %d rows of %s past %d wallets", label, page, read,
						table, sessionScaleWallets)
				}
			}
			return gorm.ErrInvalidTransaction
		})
		if err != gorm.ErrInvalidTransaction {
			t.Fatalf("%s: %v", label, err)
		}
	}
	pageReads("the first page", 0)
	pageReads("a page with a cursor", sessionScaleWallets/2)

	testutil.MustExec(t, f.db, `UPDATE evm_sweep_sessions SET status = 'planned', planning_cursor = NULL,
		lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL WHERE id = ?`, sessionID)
	err := f.db.Transaction(func(tx *gorm.DB) error {
		before := rowsRead(t, tx, "evm_sweep_items")
		candidate, found, err := nextReservableSweepItem(ctx, tx, []uuid.UUID{f.blockchainID}, TronProfile.Namespace,
			tronSweepStandards, time.Minute, nil)
		if err != nil || !found || candidate.ItemID == uuid.Nil {
			t.Fatalf("window: %v %v %v", candidate, found, err)
		}
		if read := rowsRead(t, tx, "evm_sweep_items") - before; read > 4*sweepReservationCandidateWindow {
			t.Errorf("the reservation window read %d items of a session of %d, want about its %d",
				read, sessionScaleWallets, sweepReservationCandidateWindow)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
