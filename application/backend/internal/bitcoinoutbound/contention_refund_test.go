package bitcoinoutbound

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/withdrawalreaper"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Holds a replica's signing transaction open at its intent, after its coins and holds, until the test lets it go on.
func holdSigningAtTheIntent(t *testing.T, db *gorm.DB) (entered, release chan struct{}) {
	t.Helper()
	entered, release = make(chan struct{}), make(chan struct{})
	var once sync.Once
	if err := db.Callback().Raw().Before("gorm:raw").Register("test:hold-at-the-intent", func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), "INSERT INTO bitcoin_transaction_intents") {
			once.Do(func() { close(entered) })
			<-release
		}
	}); err != nil {
		t.Fatal(err)
	}
	return entered, release
}

// A replica of the payout lane logged in as fiatless_runtime on its own pool, so two replicas really race.
func (f *outboundFixture) replica(t *testing.T, owner string, node Node) (*Worker, *gorm.DB) {
	t.Helper()
	runtime, err := gorm.Open(postgres.Open(testutil.PostgresRoleDSN(t, f.db, testutil.PostgresRuntimeRole)),
		&gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatalf("log in as fiatless_runtime: %v", err)
	}
	t.Cleanup(func() {
		if raw, err := runtime.DB(); err == nil {
			_ = raw.Close()
		}
	})
	store, err := NewStore(runtime)
	if err != nil {
		t.Fatalf("build the runtime store: %v", err)
	}
	worker, err := NewWorker(store, node, &stubFees{rate: 10}, f.signer, WorkerConfig{
		Owner: owner, NetworkIDs: []uuid.UUID{f.blockchainID},
		LeaseDuration: 5 * time.Minute,
		RetryDelay:    time.Second, ProviderID: "bitcoin-core",
	})
	if err != nil {
		t.Fatalf("build the %s worker: %v", owner, err)
	}
	return worker, runtime
}

func (f *outboundFixture) waitFor(t *testing.T, what, query, want string, args ...any) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		if got := f.scalar(t, query, args...); got == want {
			return
		} else if time.Now().After(deadline) {
			t.Fatalf("waiting for %s: got %q, want %q", what, got, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Replica A signs over the treasury's only coin and holds its transaction open at the intent; replica B claims the
// next payout, whose gate saw that coin, and loses it. Ten such races leave B's payout queued with every attempt.
func TestABitcoinPayoutThatLosesCoinRacesToAnotherReplicaKeepsItsAttempts(t *testing.T) {
	f := newOutboundFixture(t)
	ctx := context.Background()
	payout := f.withdrawalID
	replicaB, runtime := f.replica(t, "replica-b", &stubNode{outcome: SendAccepted})

	for round := 1; round <= 10; round++ {
		// One coin funds one 0.005 payout and its fee, not two.
		f.fund(t, fmt.Sprintf("%064x", 0x1000+round), 0, 900_000)
		competitor := f.seedWithdrawal(t, "0.005")
		// The payout's retry delay is still running, so replica A's claim takes the competitor.
		mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp() + interval '1 hour' WHERE id = ?`,
			payout)
		replicaA, runtimeA := f.replica(t, "replica-a", &stubNode{outcome: SendAccepted})
		entered, release := holdSigningAtTheIntent(t, runtimeA)
		var wg sync.WaitGroup
		var errA, errB error
		wg.Go(func() { ; errA = replicaA.ProcessNext(ctx) })
		select {
		case <-entered:
		case <-time.After(30 * time.Second):
			t.Fatalf("round %d: replica A never reached its intent", round)
		}
		mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp() WHERE id = ?`, payout)
		wg.Go(func() { ; errB = replicaB.ProcessNext(ctx) })
		// B claimed the payout and waits on the ledger account row A's signing holds.
		f.waitFor(t, "replica B's claim", `SELECT status FROM withdrawals WHERE id = ?`, "signing", payout)
		// This database's waits only: a suite sharing the server has its own.
		f.waitFor(t, "replica B's lock wait", `
			SELECT (count(*) > 0)::text FROM pg_locks AS lock JOIN pg_stat_activity AS session ON session.pid = lock.pid
			 WHERE NOT lock.granted AND session.datname = current_database()`, "true")
		close(release)
		wg.Wait()
		if errA != nil || errB != nil {
			t.Fatalf("round %d: replica A %v, replica B %v", round, errA, errB)
		}
		if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`, competitor); got != "broadcast" {
			t.Fatalf("round %d: the competitor is %s, want broadcast", round, got)
		}
		if got := f.scalar(t, `
			SELECT w.status || '/' || w.attempt_count || '/' || COALESCE(w.last_error, '-') || '/' ||
			       (SELECT count(*) FROM signed_transaction_intents WHERE withdrawal_id = w.id)
			  FROM withdrawals AS w WHERE w.id = ?`, payout); got != "queued/0/treasury_funds_insufficient/0" {
			t.Fatalf("round %d: the payout that lost the race is %s, want queued/0/treasury_funds_insufficient/0",
				round, got)
		}
	}

	// The reaper finds nothing spent; a coin for it is paid on the next cycle.
	mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp() WHERE id = ?`, payout)
	reaper, err := withdrawalreaper.NewStore(runtime)
	if err != nil {
		t.Fatalf("build the reaper: %v", err)
	}
	if _, err := reaper.FailExhausted(ctx, []uuid.UUID{f.blockchainID}, 50); err != nil {
		t.Fatalf("reap: %v", err)
	}
	f.fund(t, fmt.Sprintf("%064x", 0x2000), 0, 900_000)
	if err := replicaB.ProcessNext(ctx); err != nil {
		t.Fatalf("pay the payout: %v", err)
	}
	if got := f.scalar(t, `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`,
		payout); got != "broadcast/1" {
		t.Fatalf("after ten lost races, the reaper and a coin, the payout is %s, want broadcast/1", got)
	}
}

// One damaged row fails a repair step before the claim on every cycle: the lane still sends the payouts it can.
func TestAFailedRepairStepBeforeTheClaimStopsNoPayout(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	steps := [][2]string{
		{"adoption", "-- detected transaction is enough"},
		{"the close of stranded sends", "UPDATE outbound_broadcast_attempts AS attempt"},
		{"parking", "AS coins_gone"},
		{"the resend of reorged payouts", "SELECT id, status, tx_hash FROM withdrawals WHERE id = signed.withdrawal_id"},
	}
	for coin := range steps {
		f.fund(t, nonPalindromicTxID, coin, 900_000)
		f.seedWithdrawal(t, "0.005")
	}
	node := &stubNode{outcome: SendAccepted}
	worker := f.worker(t, node, &stubFees{rate: 10})
	var failing string
	failed := 0
	fail := func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), failing) {
			failed++
			_ = tx.AddError(errors.New("a damaged row"))
		}
	}
	if err := errors.Join(f.db.Callback().Row().Before("gorm:row").Register("test:fail-the-step", fail),
		f.db.Callback().Raw().Before("gorm:raw").Register("test:fail-the-step", fail)); err != nil {
		t.Fatal(err)
	}
	for _, step := range steps {
		failing, failed, node.calls = step[1], 0, 0
		if err := worker.ProcessNext(t.Context()); err != nil || failed != 1 || node.calls != 1 {
			t.Errorf("with %s failing %d time(s) the cycle sent %d payouts and answered %v, want one sent", step[0], failed,
				node.calls, err)
		}
	}
}
