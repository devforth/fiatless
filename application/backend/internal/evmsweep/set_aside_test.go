package evmsweep

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"fiatless/internal/quarantine"
	"fiatless/internal/testutil"
	"fiatless/internal/treasurycustody"
	"fiatless/internal/tronoutbound"
	ethclient "fiatless/pkg/blockchains/ethereum/utils/client"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

type tronWallet struct {
	DepositID uuid.UUID `gorm:"column:id"`
	WalletID  uuid.UUID `gorm:"column:wallet_id"`
	Address   string    `gorm:"column:address"`
}

// The fixture's own deposit wallet and nine more; funded credits each of the nine 10 TRX as well.
func tenTronWallets(t *testing.T, fixture *tronSweepFixture, funded bool) []tronWallet {
	t.Helper()
	bulkTronDepositWallets(t, fixture, 9)
	var wallets []tronWallet
	if err := fixture.db.Raw(`SELECT id, wallet_id, address FROM deposit_wallets WHERE blockchain_id = ? ORDER BY id`,
		fixture.blockchainID).Scan(&wallets).Error; err != nil || len(wallets) != 10 {
		t.Fatalf("read the ten wallets: %d, %v", len(wallets), err)
	}
	if funded {
		for _, wallet := range wallets {
			if wallet.DepositID != fixture.depositID {
				fixture.creditWallet(t, wallet.WalletID, wallet.Address, fixture.nativeAsset, "10")
			}
		}
	}
	return wallets
}

func runtimeTronWorker(t *testing.T, fixture *tronSweepFixture, runtime *gorm.DB, owner string) *TronSweepWorker {
	t.Helper()
	policies := tronSweepPolicies(t)
	store, err := NewStore(runtime, policies)
	if err != nil {
		t.Fatal(err)
	}
	executions, err := NewTronExecutionStore(runtime, policies, tronSweepFixtureResolver{key: fixture.deposit})
	if err != nil {
		t.Fatal(err)
	}
	worker, err := NewTronSweepWorker(store, executions, fixture.worker.observation, fixture.worker.planning,
		fixture.broadcaster, TronSweepWorkerConfig{
			Owner: owner, LeaseDuration: 2 * time.Minute, PlanningPageSize: 50,
			NodeTimeout: 3 * time.Second, BroadcastTimeout: 15 * time.Second,
		})
	if err != nil {
		t.Fatal(err)
	}
	return worker
}

// The wallet row no longer matches its deposit address: ErrCustodyIdentity on every page that holds it.
func breakCustodyIdentity(t *testing.T, fixture *tronSweepFixture, wallet tronWallet) (restore func()) {
	t.Helper()
	testutil.MustExec(t, fixture.db, `UPDATE wallets SET address = ? WHERE id = ?`,
		newTronSweepKey(t).Address(), wallet.WalletID)
	return func() {
		testutil.MustExec(t, fixture.db, `UPDATE wallets SET address = ? WHERE id = ?`, wallet.Address, wallet.WalletID)
	}
}

const injectedReservationRefusal = "the ledger refuses this sweep hold"

func refuseReservation(t *testing.T, db *gorm.DB, depositID uuid.UUID) (lift func()) {
	t.Helper()
	testutil.MustExec(t, db, `
		CREATE FUNCTION test_refuse_wallet_hold() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF EXISTS (SELECT 1 FROM evm_sweep_items
			            WHERE id = NEW.evm_sweep_item_id AND deposit_wallet_id = '`+depositID.String()+`'::uuid) THEN
				RAISE EXCEPTION '`+injectedReservationRefusal+`' USING ERRCODE = '23514';
			END IF;
			RETURN NEW;
		END $$`)
	testutil.MustExec(t, db, `CREATE TRIGGER test_refuse_wallet_hold BEFORE INSERT ON evm_sweep_fee_reservations
		FOR EACH ROW EXECUTE FUNCTION test_refuse_wallet_hold()`)
	return func() {
		testutil.MustExec(t, db, `DROP TRIGGER test_refuse_wallet_hold ON evm_sweep_fee_reservations`)
	}
}

func openSessionID(t *testing.T, fixture *tronSweepFixture) uuid.UUID {
	t.Helper()
	return uuid.MustParse(fixture.text(t, `
		SELECT id::text FROM evm_sweep_sessions
		 WHERE blockchain_id = ? AND chain_asset_id = ? AND completed_at IS NULL`,
		fixture.blockchainID, fixture.nativeAsset))
}

// In production the next claim waits out the lease.
func expirePlanningLease(t *testing.T, fixture *tronSweepFixture, sessionID uuid.UUID) {
	t.Helper()
	testutil.MustExec(t, fixture.db, `
		UPDATE evm_sweep_sessions SET lease_expires_at = lease_acquired_at + INTERVAL '1 microsecond'
		 WHERE id = ? AND status = 'planning'`, sessionID)
}

// Every page holding one inconsistent wallet failed, so a session stopped there every time; now the wallet waits
// for an operator after Threshold such claims and the lane, restarted or not, plans the other nine.
func TestAWalletThatBreaksEveryPlanningPageIsSetAsideAndTheOthersArePlanned(t *testing.T) {
	t.Parallel()
	fixture := newTronSweepFixture(t)
	wallets := tenTronWallets(t, fixture, false)
	poison := wallets[4]
	breakCustodyIdentity(t, fixture, poison)
	ctx := context.Background()
	var sessionID uuid.UUID
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		worker := runtimeTronWorker(t, fixture, runtime, "tron-sweeper-1")
		if err := worker.QueueSessions(ctx); err != nil {
			t.Fatalf("queue sessions: %v", err)
		}
		sessionID = openSessionID(t, fixture)
		for claim := 1; claim <= quarantine.Threshold; claim++ {
			if err := worker.PlanNext(ctx); !errors.Is(err, ErrCustodyIdentity) {
				t.Fatalf("claim %d returned %v, want the poison's %v", claim, err, ErrCustodyIdentity)
			}
			expirePlanningLease(t, fixture, sessionID)
		}
		// A new process: only the database remembers the case.
		restarted := runtimeTronWorker(t, fixture, runtime, "tron-sweeper-2")
		if err := restarted.PlanNext(ctx); err != nil {
			t.Fatalf("the restarted lane stopped at the set-aside wallet again: %v", err)
		}
	})
	if status := fixture.text(t, `SELECT status FROM evm_sweep_sessions WHERE id = ?`, sessionID); status != "planned" {
		t.Fatalf("the session is %s, want planned past the set-aside wallet", status)
	}
	if queued := fixture.scalar(t, `SELECT count(*) FROM evm_sweep_items WHERE session_id = ? AND status = 'queued'`,
		sessionID); queued != 9 {
		t.Fatalf("the session queued %d wallets, want the other nine", queued)
	}
	if poisoned := fixture.scalar(t, `SELECT count(*) FROM evm_sweep_items WHERE deposit_wallet_id = ?`,
		poison.DepositID); poisoned != 0 {
		t.Fatalf("the set-aside wallet has %d items", poisoned)
	}
	want := fmt.Sprintf("operator_attention/%d/custody_identity_inconsistent", quarantine.Threshold)
	if got := testutil.SetAsideState(t, fixture.db, quarantine.SweepPlanning, poison.DepositID); got != want {
		t.Fatalf("the poison wallet is %s, want %s", got, want)
	}
}

func TestTheConsoleReturnsASetAsideWalletToPlanning(t *testing.T) {
	t.Parallel()
	fixture := newTronSweepFixture(t)
	wallets := tenTronWallets(t, fixture, false)
	poison := wallets[4]
	restore := breakCustodyIdentity(t, fixture, poison)
	ctx := context.Background()
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		worker := runtimeTronWorker(t, fixture, runtime, "tron-sweeper")
		if err := worker.QueueSessions(ctx); err != nil {
			t.Fatalf("queue sessions: %v", err)
		}
		sessionID := openSessionID(t, fixture)
		for claim := 1; claim <= quarantine.Threshold; claim++ {
			if err := worker.PlanNext(ctx); !errors.Is(err, ErrCustodyIdentity) {
				t.Fatalf("claim %d returned %v", claim, err)
			}
			expirePlanningLease(t, fixture, sessionID)
		}
		testutil.ReturnSetAside(t, fixture.db, poison.DepositID)
		// Back in its lane: the next page holds it again, and it fails again while nothing is fixed.
		if err := worker.PlanNext(ctx); !errors.Is(err, ErrCustodyIdentity) {
			t.Fatalf("the returned wallet was not planned again: %v", err)
		}
		if got := testutil.SetAsideState(t, fixture.db, quarantine.SweepPlanning, poison.DepositID); got != "counting/1/custody_identity_inconsistent" {
			t.Fatalf("after the door the wallet is %s, want a new run", got)
		}
		expirePlanningLease(t, fixture, sessionID)
		restore()
		if err := worker.PlanNext(ctx); err != nil {
			t.Fatalf("plan the repaired wallet: %v", err)
		}
		if queued := fixture.scalar(t, `SELECT count(*) FROM evm_sweep_items WHERE session_id = ? AND status = 'queued'`,
			sessionID); queued != 10 {
			t.Fatalf("the session queued %d wallets, want all ten", queued)
		}
	})
	if got := testutil.SetAsideState(t, fixture.db, quarantine.SweepPlanning, poison.DepositID); got != "none" {
		t.Fatalf("the planned wallet still carries %s", got)
	}
}

// Ticks the reservation lane until no item is queued; a refused item is retried as soon as the lane allows.
func reserveAll(t *testing.T, fixture *tronSweepFixture, worker *TronSweepWorker, retry uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	for tick := 0; ; tick++ {
		if tick > 100 {
			t.Fatal("the reservation lane never drained")
		}
		if err := worker.ReserveNext(ctx); err != nil && !strings.Contains(err.Error(), injectedReservationRefusal) {
			t.Fatalf("tick %d: %v", tick, err)
		}
		var item uuid.UUID
		_ = fixture.db.Raw(`SELECT id FROM evm_sweep_items WHERE deposit_wallet_id = ? AND status = 'queued'
			AND attempt_count > 0`, retry).Row().Scan(&item)
		if item != uuid.Nil {
			retryItemNow(t, fixture.consolidationCore, item, worker.nodeTimeout)
		}
		if fixture.scalar(t, `SELECT count(*) FROM evm_sweep_items WHERE blockchain_id = ? AND status = 'queued'`,
			fixture.blockchainID) == 0 {
			return
		}
	}
}

func TestAWalletWhoseHoldIsRefusedIsSetAsideAndTheOthersAreReserved(t *testing.T) {
	t.Parallel()
	fixture := newTronSweepFixture(t)
	wallets := tenTronWallets(t, fixture, true)
	poison := wallets[4]
	refuseReservation(t, fixture.db, poison.DepositID)
	ctx := context.Background()
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		worker := runtimeTronWorker(t, fixture, runtime, "tron-sweeper")
		if err := worker.QueueSessions(ctx); err != nil {
			t.Fatal(err)
		}
		if err := worker.PlanNext(ctx); err != nil {
			t.Fatal(err)
		}
		reserveAll(t, fixture, worker, poison.DepositID)
	})
	if reserved := fixture.scalar(t, `SELECT count(*) FROM evm_sweep_items WHERE blockchain_id = ? AND
		status = 'reserved'`, fixture.blockchainID); reserved != 9 {
		t.Fatalf("%d wallets reserved, want the other nine", reserved)
	}
	if got := fixture.text(t, `SELECT status || '/' || skip_reason_code FROM evm_sweep_items WHERE deposit_wallet_id = ?`,
		poison.DepositID); got != "skipped/"+sweepItemMaxAttemptsReason {
		t.Fatalf("the refused item is %s", got)
	}
	want := fmt.Sprintf("operator_attention/%d/reservation_failed SQLSTATE 23514", quarantine.Threshold)
	if got := testutil.SetAsideState(t, fixture.db, quarantine.SweepItem, poison.DepositID); got != want {
		t.Fatalf("the refused wallet is %s, want %s", got, want)
	}
}

// Without the case the next session would enrol the wallet again and fail it the same way, forever.
func TestASetAsideWalletIsPlannedAgainOnlyOnceTheConsoleReturnsIt(t *testing.T) {
	t.Parallel()
	fixture := newTronSweepFixture(t)
	tenTronWallets(t, fixture, false)
	poison := fixture.depositID
	lift := refuseReservation(t, fixture.db, poison)
	ctx := context.Background()
	itemsOf := func() int64 {
		return fixture.scalar(t, `SELECT count(*) FROM evm_sweep_items WHERE deposit_wallet_id = ?`, poison)
	}
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		worker := runtimeTronWorker(t, fixture, runtime, "tron-sweeper-1")
		if err := worker.QueueSessions(ctx); err != nil {
			t.Fatal(err)
		}
		if err := worker.PlanNext(ctx); err != nil {
			t.Fatal(err)
		}
		reserveAll(t, fixture, worker, poison)
		if got := testutil.SetAsideState(t, fixture.db, quarantine.SweepItem, poison); got !=
			fmt.Sprintf("operator_attention/%d/reservation_failed SQLSTATE 23514", quarantine.Threshold) {
			t.Fatalf("the refused wallet is %s", got)
		}

		restarted := runtimeTronWorker(t, fixture, runtime, "tron-sweeper-2")
		if err := restarted.QueueSessions(ctx); err != nil {
			t.Fatal(err)
		}
		if err := restarted.PlanNext(ctx); err != nil {
			t.Fatal(err)
		}
		if sessions := fixture.scalar(t, `SELECT count(*) FROM evm_sweep_sessions WHERE status = 'planned'
			AND chain_asset_id = ?`, fixture.nativeAsset); sessions != 2 || itemsOf() != 1 {
			t.Fatalf("after a restart %d sessions planned and the wallet has %d items, want a second session "+
				"that did not enrol it", sessions, itemsOf())
		}

		testutil.ReturnSetAside(t, fixture.db, poison)
		if err := restarted.QueueSessions(ctx); err != nil {
			t.Fatal(err)
		}
		if err := restarted.PlanNext(ctx); err != nil {
			t.Fatal(err)
		}
		if itemsOf() != 2 {
			t.Fatalf("the returned wallet has %d items, want one in the next session", itemsOf())
		}
		// Back in its lane while nothing is fixed: refused again, a new run of one.
		if err := restarted.ReserveNext(ctx); err == nil || !strings.Contains(err.Error(), injectedReservationRefusal) {
			t.Fatalf("the returned wallet's first tick = %v, want the same refusal", err)
		}
		if got := testutil.SetAsideState(t, fixture.db, quarantine.SweepItem, poison); got != "counting/1/reservation_failed SQLSTATE 23514" {
			t.Fatalf("after the door the wallet is %s, want a new run", got)
		}
		lift()
		var item uuid.UUID
		if err := fixture.db.Raw(`SELECT id FROM evm_sweep_items WHERE deposit_wallet_id = ? AND status = 'queued'`,
			poison).Row().Scan(&item); err != nil {
			t.Fatal(err)
		}
		retryItemNow(t, fixture.consolidationCore, item, restarted.nodeTimeout)
		if err := restarted.ReserveNext(ctx); err != nil {
			t.Fatalf("reserve the returned wallet: %v", err)
		}
	})
	if got := fixture.text(t, `SELECT status FROM evm_sweep_items WHERE deposit_wallet_id = ? ORDER BY created_at DESC
		LIMIT 1`, poison); got != "reserved" {
		t.Fatalf("the returned wallet's item is %s, want reserved", got)
	}
	if got := testutil.SetAsideState(t, fixture.db, quarantine.SweepItem, poison); got != "none" {
		t.Fatalf("the reserved wallet still carries %s", got)
	}
}

// The database refuses the wallet's leg execution, as a guard on the row would.
func refusePreparation(t *testing.T, db *gorm.DB, depositID uuid.UUID) (lift func()) {
	t.Helper()
	testutil.MustExec(t, db, `
		CREATE FUNCTION test_refuse_wallet_preparation() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF EXISTS (SELECT 1 FROM evm_sweep_items
			            WHERE id = NEW.evm_sweep_item_id AND deposit_wallet_id = '`+depositID.String()+`'::uuid) THEN
				RAISE EXCEPTION 'the ledger refuses this sweep leg' USING ERRCODE = '23514';
			END IF;
			RETURN NEW;
		END $$`)
	testutil.MustExec(t, db, `CREATE TRIGGER test_refuse_wallet_preparation BEFORE INSERT ON evm_sweep_leg_executions
		FOR EACH ROW EXECUTE FUNCTION test_refuse_wallet_preparation()`)
	return func() {
		testutil.MustExec(t, db, `DROP TRIGGER test_refuse_wallet_preparation ON evm_sweep_leg_executions`)
	}
}

// A reserved wallet whose preparation claim rolled back was first in line on every claim of the lane; now it waits
// for an operator after quarantine.Threshold claims, and the other nine are prepared.
func TestAWalletWhosePreparationKeepsFailingIsSetAsideAndTheOthersArePrepared(t *testing.T) {
	t.Parallel()
	fixture := newTronSweepFixture(t)
	wallets := tenTronWallets(t, fixture, true)
	poison := wallets[4]
	ctx := context.Background()
	networks := []uuid.UUID{fixture.blockchainID}
	executions := func(runtime *gorm.DB) *ExecutionStore {
		store, err := NewTronExecutionStore(runtime, tronSweepPolicies(t), tronSweepFixtureResolver{key: fixture.deposit})
		if err != nil {
			t.Fatal(err)
		}
		return store
	}
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		worker := runtimeTronWorker(t, fixture, runtime, "tron-sweeper")
		if err := worker.QueueSessions(ctx); err != nil {
			t.Fatal(err)
		}
		if err := worker.PlanNext(ctx); err != nil {
			t.Fatal(err)
		}
		reserveAll(t, fixture, worker, uuid.Nil)
	})
	if reserved := fixture.scalar(t, `SELECT count(*) FROM evm_sweep_items WHERE blockchain_id = ? AND
		status = 'reserved'`, fixture.blockchainID); reserved != 10 {
		t.Fatalf("%d wallets reserved, want all ten", reserved)
	}
	poisonItem := uuid.MustParse(fixture.text(t, `SELECT id::text FROM evm_sweep_items WHERE deposit_wallet_id = ?`,
		poison.DepositID))
	lift := refusePreparation(t, fixture.db, poison.DepositID)
	prepared := map[uuid.UUID]bool{}
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		refused := 0
		for claim := 0; claim < 20; claim++ {
			lease, err := executions(runtime).ClaimPreparation(ctx, "tron-preparer", time.Minute, networks)
			if errors.Is(err, ErrNoPreparation) {
				break
			}
			if errors.Is(err, ErrExecutionConflict) {
				refused++
				continue
			}
			if err != nil {
				t.Fatalf("claim %d: %v", claim, err)
			}
			prepared[lease.ItemID] = true
		}
		if refused != quarantine.Threshold || len(prepared) != 9 || prepared[poisonItem] {
			t.Fatalf("%d claims refused and %d other wallets prepared, want %d and nine", refused, len(prepared),
				quarantine.Threshold)
		}
	})
	want := fmt.Sprintf("operator_attention/%d/preparation_claim_refused SQLSTATE 23514", quarantine.Threshold)
	if got := testutil.SetAsideState(t, fixture.db, quarantine.SweepItem, poison.DepositID); got != want {
		t.Fatalf("the poison wallet is %s, want %s", got, want)
	}

	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		// A new process: only the database remembers the case.
		if _, err := executions(runtime).ClaimPreparation(ctx, "tron-preparer-2", time.Minute,
			networks); !errors.Is(err, ErrNoPreparation) {
			t.Fatalf("after a restart the claim = %v, want the set-aside wallet passed by", err)
		}
		testutil.ReturnSetAside(t, fixture.db, poison.DepositID)
		if _, err := executions(runtime).ClaimPreparation(ctx, "tron-preparer-2", time.Minute,
			networks); !errors.Is(err, ErrExecutionConflict) {
			t.Fatalf("the returned wallet's claim = %v, want it taken and refused again", err)
		}
		if got := testutil.SetAsideState(t, fixture.db, quarantine.SweepItem, poison.DepositID); got !=
			"counting/1/preparation_claim_refused SQLSTATE 23514" {
			t.Fatalf("after the door the wallet is %s, want a new run", got)
		}
		lift()
		lease, err := executions(runtime).ClaimPreparation(ctx, "tron-preparer-2", time.Minute, networks)
		if err != nil || lease.ItemID != poisonItem {
			t.Fatalf("prepare the repaired wallet = %v", err)
		}
	})
	if got := testutil.SetAsideState(t, fixture.db, quarantine.SweepItem, poison.DepositID); got != "none" {
		t.Fatalf("the prepared wallet still carries %s", got)
	}
}

// The claim of the wallet's leg matches no row, as when the candidate query admits a leg the claim does not select.
func refuseClaim(t *testing.T, db *gorm.DB, depositID uuid.UUID) {
	t.Helper()
	testutil.MustExec(t, db, `
		CREATE FUNCTION test_refuse_wallet_claim() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF NEW.status = 'signing' AND EXISTS (SELECT 1 FROM evm_sweep_items
			            WHERE id = NEW.evm_sweep_item_id AND deposit_wallet_id = '`+depositID.String()+`'::uuid) THEN
				RETURN NULL;
			END IF;
			RETURN NEW;
		END $$`)
	testutil.MustExec(t, db, `CREATE TRIGGER test_refuse_wallet_claim BEFORE UPDATE ON evm_sweep_leg_executions
		FOR EACH ROW EXECUTE FUNCTION test_refuse_wallet_claim()`)
}

// A login as the runtime role, so goroutines get connections of their own.
func runtimeLogin(t *testing.T, db *gorm.DB) *gorm.DB {
	t.Helper()
	runtime, err := gorm.Open(postgres.Open(testutil.PostgresRoleDSN(t, db, testutil.PostgresRuntimeRole)),
		&gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if sqlDB, err := runtime.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	return runtime
}

// Waits until n sessions of this test's database wait on a lock, or done closes first.
func waitForLockWaiters(t *testing.T, db *gorm.DB, n int64, done <-chan struct{}) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); {
		var waiting int64
		if err := db.Raw(`SELECT count(DISTINCT lock.pid) FROM pg_locks AS lock
			JOIN pg_stat_activity AS activity ON activity.pid = lock.pid
			WHERE NOT lock.granted AND activity.datname = current_database()`).Scan(&waiting).Error; err != nil {
			t.Fatal(err)
		}
		if waiting >= n {
			return
		}
		select {
		case <-done:
			return
		case <-time.After(5 * time.Millisecond):
		}
	}
	t.Fatalf("%d sessions never waited on a lock", n)
}

// A head whose own claim matches nothing answered ErrNoPreparation on every claim, silently, and starved the
// wallets behind it: it is counted, set aside, and the others are prepared.
func TestAHeadThatRefusesItsOwnClaimIsSetAsideAndTheOthersArePrepared(t *testing.T) {
	t.Parallel()
	fixture := newTronSweepFixture(t)
	poison := tenTronWallets(t, fixture, true)[4]
	ctx := context.Background()
	networks := []uuid.UUID{fixture.blockchainID}
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		worker := runtimeTronWorker(t, fixture, runtime, "tron-sweeper")
		if err := worker.QueueSessions(ctx); err != nil {
			t.Fatal(err)
		}
		if err := worker.PlanNext(ctx); err != nil {
			t.Fatal(err)
		}
		reserveAll(t, fixture, worker, uuid.Nil)
	})
	poisonItem := uuid.MustParse(fixture.text(t, `SELECT id::text FROM evm_sweep_items WHERE deposit_wallet_id = ?`,
		poison.DepositID))
	refuseClaim(t, fixture.db, poison.DepositID)
	prepared := map[uuid.UUID]bool{}
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := NewTronExecutionStore(runtime, tronSweepPolicies(t), tronSweepFixtureResolver{key: fixture.deposit})
		if err != nil {
			t.Fatal(err)
		}
		// Nine to prepare and the refusals to set the head aside, wherever it stands in the queue, and one to spare.
		for claim := 0; claim < 9+quarantine.Threshold+1; claim++ {
			lease, err := store.ClaimPreparation(ctx, "tron-preparer", time.Minute, networks)
			if errors.Is(err, ErrNoPreparation) {
				continue
			}
			if err != nil {
				t.Fatalf("claim %d: %v", claim, err)
			}
			prepared[lease.ItemID] = true
		}
	})
	want := fmt.Sprintf("operator_attention/%d/preparation_claim_refused", quarantine.Threshold)
	if got := testutil.SetAsideState(t, fixture.db, quarantine.SweepItem, poison.DepositID); got != want ||
		len(prepared) != 9 || prepared[poisonItem] {
		t.Fatalf("%d other wallets prepared and the refusing one is %s: want nine and %s", len(prepared), got, want)
	}
}

// Two claims race for one head; the loser's ErrNoPreparation is the race's, never the wallet's.
func TestTheLoserOfAPreparationRaceIsNotCounted(t *testing.T) {
	t.Parallel()
	fixture := newTronSweepFixture(t)
	fixture.sweepToReservation(t)
	store, err := NewTronExecutionStore(runtimeLogin(t, fixture.db), tronSweepPolicies(t),
		tronSweepFixtureResolver{key: fixture.deposit})
	if err != nil {
		t.Fatal(err)
	}
	holder := fixture.db.Begin()
	defer holder.Rollback()
	testutil.MustExec(t, holder, `SELECT id FROM evm_sweep_sessions WHERE id = ? FOR UPDATE`, fixture.sessionID)
	type claim struct {
		lease *PreparationLease
		err   error
	}
	claims := make(chan claim, 2)
	for _, owner := range []string{"tron-preparer-1", "tron-preparer-2"} {
		go func() {
			lease, err := store.ClaimPreparation(context.Background(), owner, time.Minute,
				[]uuid.UUID{fixture.blockchainID})
			claims <- claim{lease, err}
		}()
	}
	waitForLockWaiters(t, fixture.db, 2, nil)
	if err := holder.Commit().Error; err != nil {
		t.Fatal(err)
	}
	first, second := <-claims, <-claims
	if first.err != nil {
		first, second = second, first
	}
	if first.err != nil || first.lease == nil || !errors.Is(second.err, ErrNoPreparation) {
		t.Fatalf("claims = %+v %v and %+v %v, want one lease and one race lost", first.lease, first.err,
			second.lease, second.err)
	}
	if got := testutil.SetAsideState(t, fixture.db, quarantine.SweepItem, fixture.depositID); got != "none" {
		t.Fatalf("the race's loser counted against the wallet: %s", got)
	}
}

type revertAnswer struct{}

func (revertAnswer) Error() string  { return "execution reverted: the holder is blacklisted" }
func (revertAnswer) ErrorCode() int { return 3 }

func TestOnlyAFailureAboutTheWalletCountsTowardSettingItAside(t *testing.T) {
	t.Parallel()
	live := context.Background()
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	outage := errors.New("dial tcp: connection refused")
	cases := []struct {
		name   string
		ctx    context.Context
		err    error
		counts bool
	}{
		{"a refusal by the ledger", live, fmt.Errorf("hold: %w", &pgconn.PgError{Code: "23514"}), true},
		{"a native transfer the node says reverts", live, &NativePlanningRPCError{cause: revertAnswer{}}, true},
		{"a token transfer the node says reverts", live, &ERC20PlanningRPCError{cause: revertAnswer{}}, true},
		{"an EVM balance read unanswered", live, &NativeObservationRPCError{cause: outage}, false},
		{"an EVM token balance read unanswered", live, &ERC20ObservationRPCError{cause: outage}, false},
		{"an EVM native estimate unanswered", live, &NativePlanningRPCError{cause: outage}, false},
		{"an EVM token estimate unanswered", live, &ERC20PlanningRPCError{cause: outage}, false},
		{"a Tron node", live, &TronSweepRPCError{cause: outage}, false},
		{"a Solana node", live, &SolanaSweepRPCError{cause: outage}, false},
		{"an XRPL node", live, &XRPLSweepRPCError{cause: outage}, false},
		{"the scanner behind the head", live, ErrCheckpointUnavailable, false},
		{"a quote outlived by the node", live, ErrPlanningEvidenceExpired, false},
		{"a tick out of time", ended, errors.New("anything"), false},
		{"a deadlock", live, &pgconn.PgError{Code: "40P01"}, false},
	}
	for _, shared := range []error{
		ErrPolicyDrift, ErrPolicyUnavailable,
		ErrNativeObservationNode, ErrERC20ObservationNode, ErrNativePlanNode, ErrERC20PlanNode,
		ErrTronObservationNode, ErrTronPlanningNode, ErrTronTRC20PlanNode,
		ErrSolanaObservationNode, ErrSolanaPlanningNode, ErrSolanaSPLPlanNode, ErrXRPLObservationNode,
	} {
		cases = append(cases, struct {
			name   string
			ctx    context.Context
			err    error
			counts bool
		}{"shared: " + shared.Error(), live, fmt.Errorf("reserve: %w", shared), false})
	}
	for _, tc := range cases {
		if got := sweepItemSpecific(tc.ctx, tc.err); got != tc.counts {
			t.Errorf("%s counts toward setting the wallet aside = %t, want %t", tc.name, got, tc.counts)
		}
	}
}

// A blacklist or a pause is the token's own answer to the wallet's transfer: the item and its case name it, and
// nothing else is named so.
func TestOnlyTheTokensRefusalIsNamedAsIt(t *testing.T) {
	t.Parallel()
	outage := errors.New("dial tcp: connection refused")
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"an ERC-20 transfer the node says reverts", &ERC20PlanningRPCError{cause: revertAnswer{}},
			treasurycustody.TokenRefusesTransfer},
		{"a TRC-20 transfer java-tron refuses", fmt.Errorf("plan: %w", tronoutbound.ErrTransferRefused),
			treasurycustody.TokenRefusesTransfer},
		{"an ERC-20 estimate unanswered", &ERC20PlanningRPCError{cause: outage}, "reservation_failed"},
		{"a native transfer the node says reverts", &NativePlanningRPCError{cause: revertAnswer{}}, "reservation_failed"},
		{"a refusal by the ledger", fmt.Errorf("hold: %w", &pgconn.PgError{Code: "23514"}), "reservation_failed"},
	} {
		if got := sweepItemFailureCode(tc.err); got != tc.want {
			t.Errorf("%s is named %q, want %q", tc.name, got, tc.want)
		}
	}
}

// The recorded mainnet refusals on the wire, read by the product's own client as planning reads the transfer: its
// error keeps the node's answer, so the refusal is still named, and charged as an answer. reth answers USDT's assert
// -32003 "EVM error: InvalidFEOpcode".
func TestARecordedRefusalIsNamedThroughTheProductsClient(t *testing.T) {
	t.Parallel()
	for _, name := range []string{
		"ethereum-mainnet-usdt-call-from-blacklisted.json", "ethereum-mainnet-usdc-call-from-blacklisted.json",
		"ethereum-mainnet-usdt-call-overdrawn-reth.json",
	} {
		refusal := testutil.RecordedEthCallError(t, name)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var request struct {
				ID json.RawMessage `json:"id"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "error": refusal})
		}))
		t.Cleanup(server.Close)
		node, err := ethclient.NewRestrictedEthereumClient(server.URL, 1000, true)
		if err != nil {
			t.Fatal(err)
		}
		token := common.HexToAddress("0xdAC17F958D2ee523a2206206994597C13D831ec7")
		_, err = node.CallAtCanonicalHash(context.Background(), ethereum.CallMsg{
			From: common.HexToAddress("0x41cf80852ee6ad1972cdbe69ed6a17951d2da546"), To: &token,
			Data: []byte{0xa9, 0x05, 0x9c, 0xbb},
		}, common.HexToHash("0x01"))
		if got := sweepItemFailureCode(&ERC20PlanningRPCError{cause: err}); got != treasurycustody.TokenRefusesTransfer {
			t.Errorf("%s through the client (%v) is named %q, want the token's refusal", name, err, got)
		}
		if !sweepItemSpecific(context.Background(), &ERC20PlanningRPCError{cause: err}) {
			t.Errorf("%s through the client is read as an unanswered node, not charged to the item", name)
		}
	}
}

func TestOnlyAConflictOfTheLegItselfCountsTowardSettingItsWalletAside(t *testing.T) {
	t.Parallel()
	laneIndex := &pgconn.PgError{Code: "23505", ConstraintName: "uq_evm_sweep_nonce_allocations_one_nonterminal"}
	for _, tc := range []struct {
		name   string
		err    error
		counts bool
	}{
		{"evidence the leg conflicts with", ErrExecutionConflict, true},
		{"a refusal by the ledger", fmt.Errorf("materialize: %w", &pgconn.PgError{Code: "23514"}), true},
		{"no work, or a race", ErrNoPreparation, false},
		{"a session gone", ErrNoReservablePlan, false},
		{"a top-up not settled yet", ErrDependentTopUpDeferred, false},
		{"another owner's address lane", ErrExecutionLaneBusy, false},
		{"another owner's address lane, by its index", fmt.Errorf("allocate: %w", laneIndex), false},
		{"a lost lease", ErrExecutionLeaseLost, false},
		{"a serialization failure", &pgconn.PgError{Code: "40001"}, false},
		{"the server shutting down", &pgconn.PgError{Code: "57P01"}, false},
		{"a policy change", ErrPolicyDrift, false},
		{"no policy on this replica", ErrPolicyUnavailable, false},
		{"the scanner behind the head", ErrCheckpointUnavailable, false},
		{"a tick out of time", context.DeadlineExceeded, false},
	} {
		if got := preparationItemSpecific(tc.err); got != tc.counts {
			t.Errorf("%s counts toward setting the wallet aside = %t, want %t", tc.name, got, tc.counts)
		}
	}
}

func TestOnlyAConflictOfTheCaseItselfCountsTowardSettingASweepCaseAside(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		err    error
		counts bool
	}{
		{"evidence the case conflicts with", ErrSweepReconciliationConflict, true},
		{"a refusal by the ledger", fmt.Errorf("claim: %w", &pgconn.PgError{Code: "23514"}), true},
		{"no work", ErrNoSweepReconciliation, false},
		{"a lost lease", ErrSweepReconciliationLeaseLost, false},
		{"a serialization failure", &pgconn.PgError{Code: "40001"}, false},
		{"the server shutting down", &pgconn.PgError{Code: "57P01"}, false},
		{"no policy on this replica", ErrPolicyUnavailable, false},
		{"the scanner behind the head", ErrCheckpointUnavailable, false},
		{"a tick cancelled", context.Canceled, false},
	} {
		if got := sweepReconciliationCaseSpecific(tc.err); got != tc.counts {
			t.Errorf("%s counts toward setting the case aside = %t, want %t", tc.name, got, tc.counts)
		}
	}
}

// A serialization failure is the database's, never the wallet's: it never counts toward setting one aside.
func TestATransientFailureNeverCountsTowardSettingAWalletAside(t *testing.T) {
	t.Parallel()
	fixture := newTronSweepFixture(t)
	wallets := tenTronWallets(t, fixture, false)
	poison := wallets[4]
	testutil.MustExec(t, fixture.db, `
		CREATE FUNCTION test_transient_planning() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF NEW.deposit_wallet_id = '`+poison.DepositID.String()+`'::uuid THEN
				RAISE EXCEPTION 'could not serialize access' USING ERRCODE = '40001';
			END IF;
			RETURN NEW;
		END $$`)
	testutil.MustExec(t, fixture.db, `CREATE TRIGGER test_transient_planning BEFORE INSERT ON evm_sweep_items
		FOR EACH ROW EXECUTE FUNCTION test_transient_planning()`)
	ctx := context.Background()
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		worker := runtimeTronWorker(t, fixture, runtime, "tron-sweeper")
		if err := worker.QueueSessions(ctx); err != nil {
			t.Fatalf("queue sessions: %v", err)
		}
		sessionID := openSessionID(t, fixture)
		for claim := 0; claim <= quarantine.Threshold; claim++ {
			var refusal *pgconn.PgError
			if err := worker.PlanNext(ctx); !errors.As(err, &refusal) || refusal.Code != "40001" {
				t.Fatalf("claim %d returned %v, want the serialization failure", claim, err)
			}
			expirePlanningLease(t, fixture, sessionID)
		}
		testutil.MustExec(t, fixture.db, `DROP TRIGGER test_transient_planning ON evm_sweep_items`)
		if err := worker.PlanNext(ctx); err != nil {
			t.Fatalf("plan once the database answers: %v", err)
		}
	})
	if got := testutil.SetAsideState(t, fixture.db, quarantine.SweepPlanning, poison.DepositID); got != "none" {
		t.Fatalf("serialization failures left %s", got)
	}
	if queued := fixture.scalar(t, `SELECT count(*) FROM evm_sweep_items WHERE blockchain_id = ? AND status = 'queued'`,
		fixture.blockchainID); queued != 10 {
		t.Fatalf("the session queued %d wallets, want all ten", queued)
	}
}
