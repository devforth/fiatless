package schemarules

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// Two runtime sessions on the fixture's database, closed with the test.
func (f *balanceFixture) runtimeSessions(t *testing.T) (*gorm.DB, *gorm.DB) {
	t.Helper()
	dsn := testutil.PostgresRoleDSN(t, f.db, testutil.PostgresRuntimeRole)
	var sessions [2]*gorm.DB
	for i := range sessions {
		session, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if plain, err := session.DB(); err == nil {
				_ = plain.Close()
			}
		})
		sessions[i] = session
	}
	return sessions[0], sessions[1]
}

// Waits until a session waits for a lock the holding transaction holds; fails if done delivers first. It asks on
// another of pool's connections: inside a transaction pg_stat_activity is the snapshot of its first read.
func waitForLockOf(t *testing.T, pool, holding *gorm.DB, done <-chan error) {
	t.Helper()
	var pid int
	if err := holding.Raw(`SELECT pg_backend_pid()`).Row().Scan(&pid); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		var blocked bool
		// As the runtime: another role's waits read as NULL in pg_stat_activity.
		if err := pool.Raw(`
			SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			                WHERE ? = ANY (pg_blocking_pids(pid)) AND wait_event_type = 'Lock')`, pid).
			Row().Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			return
		}
		select {
		case err := <-done:
			t.Fatalf("the second writer finished before the first ended: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the second writer never waited for the first")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A writer that inserts an older movement and a writer that reverts the wallet's newest transaction, at once, the first
// holding its write while the second waits for the kept row, in both orders: whether the first commits or rolls back,
// the kept date is the history's. A recount that read before taking the row would keep the first's absence.
func TestTwoWritersAtOnceKeepEachWalletsLastActivity(t *testing.T) {
	t.Parallel()
	for _, first := range []string{"writes an older movement", "reverts the newest"} {
		for _, outcome := range []string{"commits", "rolls back"} {
			t.Run("the first "+first+", the first "+outcome, func(t *testing.T) {
				f := seedBalanceFixture(t, "tron", "2b6653dc", "TWalletActivityRaceTreasury0000001")
				const address = "TWalletActivityRaceCustomer0000001"
				wallet := f.customer(t, 1, address)
				previous := f.effect(t, "detected", "observed", "provisional", "balance_delta", address, "1")
				older := f.effect(t, "detected", "observed", "provisional", "balance_delta", address, "2")
				newest := f.effect(t, "detected", "observed", "provisional", "balance_delta", address, "3")
				// The older movement waits uncreated: its event and transaction exist, its effect is the write.
				mustExec(t, f.db, `DELETE FROM chain_effects WHERE event_id = ?`, older.eventID)
				f.requireActivity(t, "before the writers", wallet, newest.blockTime)

				movement := func(tx *gorm.DB) error {
					return tx.Exec(`
						INSERT INTO chain_effects (id, blockchain_id, event_id, effect_key, effect_index,
						    chain_asset_id, address, amount, raw_amount, kind)
						VALUES (gen_random_uuid(), ?, ?, 'race:older', 0, ?, ?, 2, '2', 'balance_delta')`,
						f.blockchainID, older.eventID, f.assetID, address).Error
				}
				revert := func(tx *gorm.DB) error {
					return tx.Exec(`UPDATE chain_transactions SET state = 'reverted', reverted_at = now() WHERE id = ?`,
						newest.transactionID).Error
				}
				firstWrite, secondWrite := movement, revert
				if first == "reverts the newest" {
					firstWrite, secondWrite = revert, movement
				}
				holder, waiter := f.runtimeSessions(t)
				hold := holder.Begin()
				if err := firstWrite(hold); err != nil {
					t.Fatal(err)
				}
				waited := make(chan error, 1)
				go func() { waited <- waiter.Transaction(func(tx *gorm.DB) error { return secondWrite(tx) }) }()
				waitForLockOf(t, holder, hold, waited)
				end := hold.Commit
				if outcome == "rolls back" {
					end = hold.Rollback
				}
				if err := end().Error; err != nil {
					t.Fatal(err)
				}
				select {
				case err := <-waited:
					if err != nil {
						t.Fatalf("the second writer: %v", err)
					}
				case <-time.After(20 * time.Second):
					t.Fatal("the second writer never finished")
				}
				// The older movement counts once written, the newest until reverted.
				want := older.blockTime
				switch {
				case first == "writes an older movement" && outcome == "rolls back":
					want = previous.blockTime
				case first == "reverts the newest" && outcome == "rolls back":
					want = newest.blockTime
				}
				f.requireActivity(t, "after both", wallet, want)
			})
		}
	}
}

// Two writers of a wallet's first movements at once: the second waits for the first's new row, then dates it by the
// later of the two, with no unique violation.
func TestTwoFirstMovementsOfAWalletAtOnceMakeOneRow(t *testing.T) {
	t.Parallel()
	f := seedBalanceFixture(t, "tron", "2b6653dc", "TWalletActivityRaceTreasury0000002")
	const address = "TWalletActivityRaceCustomer0000002"
	wallet := f.customer(t, 1, address)
	earlier := f.effect(t, "detected", "observed", "provisional", "balance_delta", address, "1")
	later := f.effect(t, "detected", "observed", "provisional", "balance_delta", address, "2")
	// Only the events stay: no movement, so no row yet.
	mustExec(t, f.db, `DELETE FROM chain_effects WHERE event_id IN (?, ?)`, earlier.eventID, later.eventID)
	testutil.WithTriggersDisabled(t, f.db, "wallet_activity", func(tx *gorm.DB) {
		mustExec(t, tx, `DELETE FROM wallet_activity WHERE wallet_id = ?`, wallet)
	})
	f.requireActivity(t, "before the writers", wallet, "no row")
	effect := func(tx *gorm.DB, event fmt.Stringer, key string) error {
		return tx.Exec(`
			INSERT INTO chain_effects (id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address,
			    amount, raw_amount, kind)
			VALUES (gen_random_uuid(), ?, ?, ?, 0, ?, ?, 1, '1', 'balance_delta')`,
			f.blockchainID, event.String(), key, f.assetID, address).Error
	}
	holder, waiter := f.runtimeSessions(t)
	hold := holder.Begin()
	if err := effect(hold, earlier.eventID, "race:first"); err != nil {
		t.Fatal(err)
	}
	waited := make(chan error, 1)
	go func() {
		waited <- waiter.Transaction(func(tx *gorm.DB) error { return effect(tx, later.eventID, "race:second") })
	}()
	waitForLockOf(t, holder, hold, waited)
	if err := hold.Commit().Error; err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-waited:
		if err != nil {
			t.Fatalf("the second writer: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the second writer never finished")
	}
	f.requireActivity(t, "after both", wallet, later.blockTime)
}

// The kept rows are locked by every movement write, a pending one too, so two writers that move two wallets in
// opposite orders deadlock: PostgreSQL ends one with 40P01, which the scanner retries at its next step and a history
// page waits out as back-pressure (historybackfill commitPageFailure), and the other commits.
func TestTwoWritersOfTwoWalletsInOppositeOrdersLoseOneToADeadlock(t *testing.T) {
	t.Parallel()
	f := seedBalanceFixture(t, "tron", "2b6653dc", "TWalletActivityRaceTreasury0000003")
	addresses := []string{"TWalletActivityRaceCustomer0000031", "TWalletActivityRaceCustomer0000032"}
	var events [2][2]seededEffect
	for i, address := range addresses {
		f.customer(t, i+1, address)
		f.effect(t, "detected", "observed", "provisional", "balance_delta", address, "1")
		for writer := range events {
			events[writer][i] = f.effect(t, "detected", "observed", "provisional", "balance_delta", address, "1")
			mustExec(t, f.db, `DELETE FROM chain_effects WHERE event_id = ?`, events[writer][i].eventID)
		}
	}
	effect := func(tx *gorm.DB, writer, wallet int) error {
		return tx.Exec(`
			INSERT INTO chain_effects (id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address,
			    amount, raw_amount, kind)
			VALUES (gen_random_uuid(), ?, ?, 'deadlock', 0, ?, ?, 1, '1', 'balance_delta')`,
			f.blockchainID, events[writer][wallet].eventID, f.assetID, addresses[wallet]).Error
	}
	one, two := f.runtimeSessions(t)
	first, second := one.Begin(), two.Begin()
	if err := effect(first, 0, 0); err != nil {
		t.Fatal(err)
	}
	if err := effect(second, 1, 1); err != nil {
		t.Fatal(err)
	}
	crossed := make(chan error, 1)
	go func() { crossed <- effect(first, 0, 1) }()
	waitForLockOf(t, two, second, crossed)
	lost := []error{effect(second, 1, 0)}
	select {
	case err := <-crossed:
		lost = append(lost, err)
	case <-time.After(20 * time.Second):
		t.Fatal("the first writer never finished its second movement")
	}
	var deadlocked, went int
	for i, err := range lost {
		var refused *pgconn.PgError
		switch {
		case err == nil:
			went++
			if commit := []*gorm.DB{second, first}[i].Commit().Error; commit != nil {
				t.Fatal(commit)
			}
		case errors.As(err, &refused) && refused.Code == "40P01":
			deadlocked++
			_ = []*gorm.DB{second, first}[i].Rollback()
		default:
			t.Fatalf("a writer failed with %v, want 40P01", err)
		}
	}
	if deadlocked != 1 || went != 1 {
		t.Fatalf("%d writers deadlocked and %d went through, want one each", deadlocked, went)
	}
}
