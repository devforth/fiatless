package xrploutbound

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Base 10 XRP, owner count 0: the fixture's 12.5 XRP payout and its 12-drop fee need 22_500_012 drops.
const (
	reserveBaseDrops = 10_000_000
	payoutDrops      = 12_500_000
	testFeeDrops     = 12
)

type reserveNode struct {
	balance   int64
	ledger    uint32
	readErr   error
	submitted int
}

func (n *reserveNode) AccountState(context.Context, string) (AccountState, error) {
	if n.readErr != nil {
		return AccountState{}, n.readErr
	}
	n.ledger++
	return AccountState{Sequence: 7, ValidatedLedger: 900 + n.ledger, BalanceDrops: n.balance}, nil
}

func (n *reserveNode) NetworkReserve(context.Context) (NetworkReserve, error) {
	return NetworkReserve{BaseDrops: reserveBaseDrops, IncrementDrops: 2_000_000}, nil
}

func (n *reserveNode) TrustLine(context.Context, string, string, string) (TrustLine, error) {
	return TrustLine{}, errors.New("a native payout reads no trust line")
}

func (n *reserveNode) Submit(context.Context, string) (SendOutcome, string, error) {
	n.submitted++
	return SendAccepted, "rippled-1", nil
}

// Runs the lane as the role it has in production; the fixture was seeded as the owner.
func (f *fixture) asRuntime(t *testing.T, node Node, run func(store *Store, worker *Worker)) {
	t.Helper()
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := NewStore(runtime)
		if err != nil {
			t.Fatalf("build the runtime store: %v", err)
		}
		worker, err := NewWorker(store, node, f.signer, WorkerConfig{
			Owner: "xrpl-reserve", ProviderID: "rippled",
			NetworkIDs: []uuid.UUID{f.blockchainID}, LeaseDuration: 5 * time.Minute,
			LedgerWindow: 20, FeeDrops: testFeeDrops,
		})
		if err != nil {
			t.Fatalf("build the worker: %v", err)
		}
		run(store, worker)
	})
}

func (f *fixture) assertWaiting(t *testing.T, withdrawalID uuid.UUID) {
	t.Helper()
	got := f.scalar(t, `
		SELECT status || '/' || attempt_count || '/' || COALESCE(last_error, '-') || '/' ||
		       (SELECT count(*) FROM signed_transaction_intents WHERE withdrawal_id = w.id) || '/' ||
		       (SELECT count(*) FROM withdrawal_reservations WHERE withdrawal_id = w.id)
		  FROM withdrawals AS w WHERE id = ?`, withdrawalID)
	if want := "queued/0/" + reserveHeldBackCode + "/0/0"; got != want {
		t.Fatalf("status/attempts/last_error/intents/holds = %s, want %s", got, want)
	}
}

func TestANativePayoutTheReserveCannotFundWaitsWithoutSpendingAnAttempt(t *testing.T) {
	f := newFixture(t)
	node := &reserveNode{balance: reserveBaseDrops + payoutDrops + testFeeDrops - 1}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		for cycle := 0; cycle < 3; cycle++ {
			if err := worker.ProcessNext(context.Background()); err != nil {
				t.Fatalf("a payout waiting on the reserve failed the cycle: %v", err)
			}
		}
		f.assertWaiting(t, f.withdrawalID)
		if node.submitted != 0 || f.signer.seq != 0 {
			t.Fatalf("signed %d and submitted %d while the reserve could not fund it",
				f.signer.seq, node.submitted)
		}

		// One drop more is exactly enough: the bound is inclusive.
		node.balance++
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("a funded payout: %v", err)
		}
	})
	if got := f.scalar(t, `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "broadcast/1" {
		t.Fatalf("status/attempts after funding = %s, want broadcast/1", got)
	}
	if node.submitted != 1 {
		t.Fatalf("submitted %d times after funding, want 1", node.submitted)
	}
}

// Another payout's holds are XRP the balance still shows but will not have.
func TestAnotherPayoutsHoldsComeOffTheReserveHeadroom(t *testing.T) {
	f := newFixture(t)
	first := f.withdrawalID
	second := f.seedWithdrawal(t)
	node := &reserveNode{balance: reserveBaseDrops + 2*(payoutDrops+testFeeDrops) - 1}
	f.asRuntime(t, node, func(store *Store, worker *Worker) {
		for cycle := 0; cycle < 2; cycle++ {
			if err := worker.ProcessNext(context.Background()); err != nil {
				t.Fatalf("cycle %d: %v", cycle, err)
			}
		}
		if got := f.statusOf(t, first); got != "broadcast" {
			t.Fatalf("the first payout is %s, want broadcast", got)
		}
		f.assertWaiting(t, second)

		// The fence: a replica whose gate raced the first signing claims it anyway.
		execution, err := store.Claim(context.Background(), "other-replica",
			[]uuid.UUID{f.blockchainID}, 5*time.Minute)
		if err != nil {
			t.Fatalf("claim ungated: %v", err)
		}
		if execution.Lease.WithdrawalID != second {
			t.Fatalf("claimed %s, want the waiting payout %s", execution.Lease.WithdrawalID, second)
		}
		signings := f.signer.seq
		_, err = store.PrepareSignedTransaction(context.Background(), execution.Lease, f.signer,
			f.request(8, 950))
		if !errors.Is(err, ErrReserveUnmet) || !strings.Contains(err.Error(), treasuryAddress) {
			t.Fatalf("prepare = %v, want ErrReserveUnmet naming %s", err, treasuryAddress)
		}
		if f.signer.seq != signings {
			t.Fatal("the key signed a payout the reserve cannot fund")
		}
	})
	if got := f.scalar(t, `SELECT count(*)::text FROM signed_transaction_intents WHERE withdrawal_id = ?`,
		second); got != "0" {
		t.Fatalf("the refused payout has %s signed intents, want 0", got)
	}
}

func TestAnIdleCycleAsksTheNodeNothing(t *testing.T) {
	f := newFixture(t)
	mustExec(t, f.db, `
		UPDATE withdrawals SET next_attempt_at = clock_timestamp() + interval '1 hour' WHERE id = ?`,
		f.withdrawalID)
	f.asRuntime(t, settlementOnlyNode{t: t}, func(_ *Store, worker *Worker) {
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("an idle cycle reported %v", err)
		}
	})
}

// An unfunded account errors on account_info: the payout still spends attempts, never waits forever.
func TestATreasuryTheNodeCannotReadStillSpendsTheAttempt(t *testing.T) {
	f := newFixture(t)
	node := &reserveNode{readErr: errors.New("actNotFound")}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		err := worker.ProcessNext(context.Background())
		if err == nil || !strings.Contains(err.Error(), "actNotFound") {
			t.Fatalf("cycle = %v, want the node's error", err)
		}
	})
	if got := f.scalar(t, `
		SELECT status || '/' || attempt_count || '/' || COALESCE(last_error, '-') FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "queued/1/account_state_unavailable" {
		t.Fatalf("status/attempts/last_error = %s, want queued/1/account_state_unavailable", got)
	}
}
