package solanaoutbound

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

// The cluster's rent-exempt minimum for a data-less system account.
const treasuryRentExemptLamports = 890_880

const (
	payoutLamports = 2_500_000_000
	testFee        = 5000
)

var fundedTreasury = TreasuryBalance{
	Lamports:                 1_000_000_000_000,
	RentExemptLamports:       treasuryRentExemptLamports,
	TokenAccountRentLamports: uint64(destinationRentLamports),
}

type treasuryNode struct {
	treasury TreasuryBalance
	readErr  error
	rent     int64
	reads    int
	sent     int
}

func (n *treasuryNode) Treasury(context.Context, string) (TreasuryBalance, error) {
	n.reads++
	return n.treasury, n.readErr
}

func (n *treasuryNode) Window(context.Context) (BlockhashWindow, error) {
	return BlockhashWindow{
		Blockhash: testBlockhash, CurrentHeight: 100_000, LastValidBlockHeight: 100_100,
	}, nil
}

func (n *treasuryNode) BlockHeight(context.Context) (uint64, error) { return 100_000, nil }

func (n *treasuryNode) BlockHeightAt(context.Context, uint64) (uint64, error) {
	return 100_000, nil
}

func (n *treasuryNode) Send(context.Context, string) (SendOutcome, string, error) {
	n.sent++
	return SendAccepted, "sig", nil
}

func (n *treasuryNode) DestinationAccountRent(context.Context, string, string) (int64, error) {
	return n.rent, nil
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
			Owner: "solana-treasury", NetworkIDs: []uuid.UUID{f.blockchainID},
			LeaseDuration: time.Minute, FeeLamports: testFee, ProviderID: "solana-rpc",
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
	if want := "queued/0/" + treasuryHeldBackCode + "/0/0"; got != want {
		t.Fatalf("status/attempts/last_error/intents/holds = %s, want %s", got, want)
	}
}

func (f *fixture) waitsThenPays(t *testing.T, node *treasuryNode) {
	t.Helper()
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		for cycle := 0; cycle < 3; cycle++ {
			if err := worker.ProcessNext(context.Background()); err != nil {
				t.Fatalf("a payout waiting on the treasury failed the cycle: %v", err)
			}
		}
		f.assertWaiting(t, f.withdrawalID)
		if node.sent != 0 || f.signer.seq != 0 {
			t.Fatalf("signed %d and sent %d while the treasury could not fund it",
				f.signer.seq, node.sent)
		}

		// One lamport more is exactly enough: the bound is inclusive.
		node.treasury.Lamports++
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("a funded payout: %v", err)
		}
	})
	if got := f.scalar(t, `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "broadcast/1" {
		t.Fatalf("status/attempts after funding = %s, want broadcast/1", got)
	}
	if node.sent != 1 {
		t.Fatalf("sent %d times after funding, want 1", node.sent)
	}
}

func TestASOLPayoutBelowTheRentExemptMinimumWaitsWithoutSpendingAnAttempt(t *testing.T) {
	f := newFixture(t)
	treasury := fundedTreasury
	treasury.Lamports = payoutLamports + testFee + treasuryRentExemptLamports - 1
	f.waitsThenPays(t, &treasuryNode{treasury: treasury})
}

// Only fee and rent are SOL here, and the rent is charged even if the account exists.
func TestATokenPayoutWaitsUntilTheTreasuryCanPayTheFeeAndTheAccountRent(t *testing.T) {
	f := newSPLFixture(t)
	treasury := fundedTreasury
	treasury.Lamports = uint64(testFee+treasuryRentExemptLamports+destinationRentLamports) - 1
	f.waitsThenPays(t, &treasuryNode{treasury: treasury, rent: destinationRentLamports})
}

// Another payout's holds are lamports the balance still shows but will not have.
func TestAnotherPayoutsHoldsComeOffTheTreasuryHeadroom(t *testing.T) {
	f := newFixture(t)
	first := f.withdrawalID
	second := f.seedWithdrawal(t, f.assetID, 1, destinationPubkey)
	treasury := fundedTreasury
	treasury.Lamports = 2*(payoutLamports+testFee) + treasuryRentExemptLamports - 1
	node := &treasuryNode{treasury: treasury}
	f.asRuntime(t, node, func(store *Store, worker *Worker) {
		for cycle := 0; cycle < 2; cycle++ {
			if err := worker.ProcessNext(context.Background()); err != nil {
				t.Fatalf("cycle %d: %v", cycle, err)
			}
		}
		if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`, first); got != "broadcast" {
			t.Fatalf("the first payout is %s, want broadcast", got)
		}
		f.assertWaiting(t, second)

		// The fence: a replica whose gate raced the first signing claims it anyway.
		execution, err := store.Claim(context.Background(), "other-replica",
			[]uuid.UUID{f.blockchainID}, time.Minute)
		if err != nil {
			t.Fatalf("claim ungated: %v", err)
		}
		if execution.Lease.WithdrawalID != second {
			t.Fatalf("claimed %s, want the waiting payout %s", execution.Lease.WithdrawalID, second)
		}
		signings := f.signer.seq
		request := f.request(100_000, 100_100)
		request.Treasury = &treasury
		_, err = store.PrepareSignedTransaction(context.Background(), execution.Lease, f.signer, request)
		if !errors.Is(err, ErrTreasuryRentFloor) ||
			!strings.Contains(err.Error(), "890880-lamport minimum") {
			t.Fatalf("prepare = %v, want ErrTreasuryRentFloor naming the minimum", err)
		}
		if f.signer.seq != signings {
			t.Fatal("the key signed a payout the treasury cannot fund")
		}
	})
	if got := f.scalar(t, `SELECT count(*)::text FROM signed_transaction_intents WHERE withdrawal_id = ?`,
		second); got != "0" {
		t.Fatalf("the refused payout has %s signed intents, want 0", got)
	}
}

func TestAnIdleSolanaCycleAsksTheNodeNothing(t *testing.T) {
	f := newFixture(t)
	mustExec(t, f.db, `
		UPDATE withdrawals SET next_attempt_at = clock_timestamp() + interval '1 hour' WHERE id = ?`,
		f.withdrawalID)
	node := &treasuryNode{treasury: fundedTreasury}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("an idle cycle reported %v", err)
		}
	})
	if node.reads != 0 {
		t.Fatalf("an idle cycle read the treasury %d times", node.reads)
	}
}

// Unreadable is not held back: the payout spends its attempts as before and never waits forever.
func TestATreasuryTheSolanaNodeCannotReadStillSpendsTheAttempt(t *testing.T) {
	f := newFixture(t)
	node := &treasuryNode{readErr: errors.New("connection refused")}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		err := worker.ProcessNext(context.Background())
		if err == nil || !strings.Contains(err.Error(), "connection refused") {
			t.Fatalf("cycle = %v, want the node's error", err)
		}
	})
	if got := f.scalar(t, `
		SELECT status || '/' || attempt_count || '/' || COALESCE(last_error, '-') FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "queued/1/treasury_balance_unavailable" {
		t.Fatalf("status/attempts/last_error = %s, want queued/1/treasury_balance_unavailable", got)
	}
}
