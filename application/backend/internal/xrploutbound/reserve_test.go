package xrploutbound

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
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
	balance    int64
	ledger     uint32
	readErr    error
	reserveErr error
	reads      int
	submitted  int
}

func (n *reserveNode) AccountState(context.Context, string) (AccountState, error) {
	n.reads++
	if n.readErr != nil {
		return AccountState{}, n.readErr
	}
	n.ledger++
	return AccountState{Sequence: 7, ValidatedLedger: 900 + n.ledger, BalanceDrops: n.balance}, nil
}

func (n *reserveNode) NetworkReserve(context.Context) (NetworkReserve, error) {
	if n.reserveErr != nil {
		return NetworkReserve{}, n.reserveErr
	}
	return NetworkReserve{BaseDrops: reserveBaseDrops, IncrementDrops: 2_000_000}, nil
}

func (n *reserveNode) TrustLine(context.Context, string, string, string) (TrustLine, error) {
	return TrustLine{}, errors.New("a native payout reads no trust line")
}

func (n *reserveNode) Submit(context.Context, string) (SendOutcome, string, error) {
	n.submitted++
	return SendAccepted, "rippled-1", nil
}

func (n *reserveNode) Simulate(context.Context, map[string]any) (string, error) { return "", nil }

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
	t.Parallel()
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
	t.Parallel()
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

func (f *fixture) idle(t *testing.T) {
	t.Helper()
	mustExec(t, f.db, `
		UPDATE withdrawals SET next_attempt_at = clock_timestamp() + interval '1 hour' WHERE id = ?`,
		f.withdrawalID)
}

func TestAnIdleCycleAsksTheNodeNothing(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.idle(t)
	if err := f.store.RecordReserve(context.Background(), ReserveObservation{
		BlockchainID: f.blockchainID, Address: treasuryAddress, BalanceDrops: 50_000_000,
		BaseDrops: reserveBaseDrops, IncrementDrops: 2_000_000, ObservedLedger: 900,
	}); err != nil {
		t.Fatalf("observe the reserve: %v", err)
	}
	f.asRuntime(t, settlementOnlyNode{t: t}, func(_ *Store, worker *Worker) {
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("an idle cycle reported %v", err)
		}
	})
}

// /api/v1/balances subtracts the observed reserve and calls XRP unpayable while there is none.
func TestAnIdleLaneKeepsTheTreasuryReserveObserved(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.idle(t)
	node := &reserveNode{balance: 50_000_000}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		for cycle := 0; cycle < 3; cycle++ {
			if err := worker.ProcessNext(context.Background()); err != nil {
				t.Fatalf("idle cycle %d: %v", cycle, err)
			}
		}
		if node.reads != 1 {
			t.Fatalf("three idle cycles read the treasury %d times, want once", node.reads)
		}
		mustExec(t, f.db, `
			UPDATE xrpl_account_reserves SET observed_at = observed_at - interval '11 minutes'
			 WHERE blockchain_id = ?`, f.blockchainID)
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("a stale observation: %v", err)
		}
		if node.reads != 2 {
			t.Fatalf("a stale observation was read %d times in all, want 2", node.reads)
		}
	})
	if got := f.scalar(t, `
		SELECT reserve_base_drops::text FROM xrpl_account_reserves
		 WHERE blockchain_id = ? AND account_address = ?`, f.blockchainID, treasuryAddress); got != "10000000" {
		t.Fatalf("observed base reserve = %s, want 10000000", got)
	}
	if got := f.scalar(t, `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "queued/0" {
		t.Fatalf("an idle observation claimed the payout: %s", got)
	}
}

// A claim spends an attempt; a node that cannot answer is not a delivery, so the payout waits unclaimed.
func TestATreasuryTheNodeCannotReadWaitsWithoutSpendingAnAttempt(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	node := &reserveNode{balance: reserveBaseDrops + payoutDrops + testFeeDrops}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		// More cycles than max_attempts, failing account_info and server_state in turn.
		for cycle := 0; cycle < 12; cycle++ {
			node.readErr, node.reserveErr = errors.New("slowDown"), nil
			if cycle%2 == 1 {
				node.readErr, node.reserveErr = nil, errors.New("slowDown")
			}
			err := worker.ProcessNext(context.Background())
			if err == nil || !strings.Contains(err.Error(), "slowDown") {
				t.Fatalf("cycle %d = %v, want the node's error", cycle, err)
			}
		}
		if got := f.scalar(t, `
			SELECT status || '/' || attempt_count || '/' || lease_fencing_token FROM withdrawals WHERE id = ?`,
			f.withdrawalID); got != "queued/0/0" {
			t.Fatalf("status/attempts/fence = %s, want queued/0/0: nothing may be claimed", got)
		}

		node.readErr, node.reserveErr = nil, nil
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("the node answers again: %v", err)
		}
	})
	if got := f.scalar(t, `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "broadcast/1" {
		t.Fatalf("status/attempts after the node recovered = %s, want broadcast/1", got)
	}
	if node.submitted != 1 {
		t.Fatalf("submitted %d times, want 1", node.submitted)
	}
}

// An account never funded holds no XRP: its payouts wait for funds, named, and the lane stays healthy.
func TestAnUnfundedTreasuryWaitsForFundsWithoutSpendingAnAttempt(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	node := &reserveNode{readErr: fmt.Errorf(
		"%w: XRPL account_info failed: actNotFound (Account not found.)", ErrAccountNotFound)}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		for cycle := 0; cycle < 3; cycle++ {
			if err := worker.ProcessNext(context.Background()); err != nil {
				t.Fatalf("an unfunded treasury failed cycle %d: %v", cycle, err)
			}
		}
		f.assertWaiting(t, f.withdrawalID)

		node.readErr = nil
		node.balance = reserveBaseDrops + payoutDrops + testFeeDrops
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("a funded treasury: %v", err)
		}
	})
	if got := f.scalar(t, `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "broadcast/1" {
		t.Fatalf("status/attempts after funding = %s, want broadcast/1", got)
	}
}

func TestRippledsActNotFoundReadsAsAnUnfundedAccount(t *testing.T) {
	t.Parallel()
	for code, unfunded := range map[string]bool{"actNotFound": true, "slowDown": false} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprintf(w, `{"result":{"error":%q,"error_message":"refused","status":"error"}}`, code)
		}))
		node, err := NewNodeRPC(server.URL, server.Client())
		if err != nil {
			t.Fatal(err)
		}
		_, err = node.AccountState(context.Background(), treasuryAddress)
		server.Close()
		if err == nil || !strings.Contains(err.Error(), code) || errors.Is(err, ErrAccountNotFound) != unfunded {
			t.Fatalf("%s: AccountState = %v, want unfunded %t", code, err, unfunded)
		}
	}
}

// A rejected send requeues with its holds; once its window has closed they can never spend.
func TestTwoRejectedPayoutsDoNotHoldEachOtherBackForever(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	first := f.withdrawalID
	second := f.seedWithdrawal(t)
	var sends []PreparedTransaction
	for _, want := range []uuid.UUID{first, second} {
		execution := f.claim(t)
		if execution.Lease.WithdrawalID != want {
			t.Fatalf("claimed %s, want %s", execution.Lease.WithdrawalID, want)
		}
		prepared, err := f.store.PrepareSignedTransaction(
			context.Background(), execution.Lease, f.signer, f.request(7, 1000))
		if err != nil {
			t.Fatalf("prepare: %v", err)
		}
		sends = append(sends, prepared)
	}
	for _, prepared := range sends {
		if _, err := f.store.Broadcast(context.Background(), prepared, 0,
			func(context.Context, string) (SendOutcome, string, error) {
				return SendRejected, "", errors.New("tefBAD_AUTH")
			}); err != nil {
			t.Fatalf("broadcast: %v", err)
		}
	}

	// Either payout fits alone; both do not.
	node := &reserveNode{balance: reserveBaseDrops + payoutDrops + testFeeDrops + payoutDrops/2}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		// While the windows are open a rejected send could still land, so its holds count.
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("open windows: %v", err)
		}
		for _, id := range []uuid.UUID{first, second} {
			if got := f.scalar(t, `SELECT status || '/' || attempt_count || '/' || COALESCE(last_error, '-') FROM withdrawals WHERE id = ?`,
				id); got != "queued/1/"+reserveHeldBackCode {
				t.Fatalf("%s is %s while both windows are open, want queued/1/%s", id, got, reserveHeldBackCode)
			}
		}

		f.ingestThrough(t, closedAfter(1020))
		// The node has read the ledgers that closed the windows: before them it cannot say whether a send applied.
		node.ledger = uint32(closedAfter(1020)) - 900
		for cycle := 0; cycle < 2; cycle++ {
			if err := worker.ProcessNext(context.Background()); err != nil {
				t.Fatalf("closed windows, cycle %d: %v", cycle, err)
			}
		}
	})
	if got := f.scalar(t, `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`,
		first); got != "broadcast/2" {
		t.Fatalf("the older payout is %s once both sends are provably absent, want broadcast/2", got)
	}
	if got := f.scalar(t, `SELECT status || '/' || attempt_count || '/' || COALESCE(last_error, '-') FROM withdrawals WHERE id = ?`,
		second); got != "queued/1/"+reserveHeldBackCode {
		t.Fatalf("the newer payout is %s, want queued/1/%s behind the one now in flight", got, reserveHeldBackCode)
	}
	if node.submitted != 1 {
		t.Fatalf("submitted %d times, want 1", node.submitted)
	}
}

// The fee is XRP even when the payment is not.
func TestAnIssuedPayoutThatCannotFundItsFeeWaitsWithoutSpendingAnAttempt(t *testing.T) {
	t.Parallel()
	f := newIssuedFixture(t, false)
	node := &issuedNode{
		// Base 10 XRP and one object at 2 XRP, then one drop short of the fee.
		account: AccountState{
			Sequence: 7, ValidatedLedger: 900, BalanceDrops: 12_000_000 + testFeeDrops - 1, OwnerCount: 1,
		},
		line: TrustLine{
			Present: true, Balance: exactIssuedAmount, Limit: "20000000000000000",
			Authorized: true, ObservedLedger: 900,
		},
	}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		for cycle := 0; cycle < 3; cycle++ {
			if err := worker.ProcessNext(context.Background()); err != nil {
				t.Fatalf("an issued payout waiting on the reserve failed cycle %d: %v", cycle, err)
			}
		}
		f.assertWaiting(t, f.withdrawalID)

		node.account.BalanceDrops++
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("a funded fee: %v", err)
		}
	})
	if got := f.scalar(t, `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "broadcast/1" {
		t.Fatalf("status/attempts after funding = %s, want broadcast/1", got)
	}
}

// The fence a replica that raced the gate meets: other payouts' XRP holds come off the fee's headroom.
func TestAnIssuedPayoutsFeeComesOffWhatOtherPayoutsHold(t *testing.T) {
	t.Parallel()
	f := newIssuedFixture(t, false)
	f.payable(t)
	// Its XRP fee hold counts; its issued amount is not XRP and must not.
	inFlight := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, allowlist_revision,
			amount, raw_amount, destination_type, destination_address,
			fee_policy, status, max_attempts, next_attempt_at,
			requested_by, created_at, updated_at, external_id
		) VALUES (?, ?, ?, ?, 0.000001, '0.000001', 'address', ?,
			'normal', 'queued', 10, now(), 'xrpl-test',
			now() - interval '2 hours', now() - interval '2 hours', gen_random_uuid()::text)`,
		inFlight, f.blockchainID, f.issuedAssetID, f.revision, destinationAddress)
	claimed, err := f.store.Claim(context.Background(), "issued-worker",
		[]uuid.UUID{f.blockchainID}, 5*time.Minute)
	if err != nil || claimed.Lease.WithdrawalID != inFlight {
		t.Fatalf("claim the payout in flight: %v", err)
	}
	if _, err := f.prepare(t, claimed); err != nil {
		t.Fatalf("prepare the payout in flight: %v", err)
	}
	other := f.withdrawalID
	// The payout in flight holds part of the issued balance; this one needs all of it.
	mustExec(t, f.db, `
		WITH audit AS (
		    INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at)
		    VALUES (gen_random_uuid(), 'admin_user', 'operator@example.test', 'outbound.balance.adjustment',
		            'project_asset_account', gen_random_uuid()::text, '{"safe":true}'::jsonb, now())
		    RETURNING id)
		INSERT INTO project_asset_postings (
			id, project_asset_account_id, blockchain_id, chain_asset_id, direction, amount, raw_amount,
			role, source_type, audit_event_id, created_by, effective_at)
		SELECT gen_random_uuid(), account.id, account.blockchain_id, account.chain_asset_id, 'credit', 1, '1',
		       'adjustment', 'operator_adjustment', audit.id, 'operator@example.test', now()
		  FROM project_asset_accounts AS account, audit
		 WHERE account.blockchain_id = ? AND account.chain_asset_id = ?`,
		f.blockchainID, f.issuedAssetID)
	// The reserve, the in-flight fee, and one drop short of this payout's.
	f.reserve(t, treasuryAddress, 12_000_000+testFeeDrops+testFeeDrops-1)

	execution, err := f.store.Claim(context.Background(), "other-replica",
		[]uuid.UUID{f.blockchainID}, 5*time.Minute)
	if err != nil {
		t.Fatalf("claim ungated: %v", err)
	}
	if execution.Lease.WithdrawalID != other {
		t.Fatalf("claimed %s, want %s", execution.Lease.WithdrawalID, other)
	}
	f.signer.seen = nil
	if _, err := f.prepare(t, execution); !errors.Is(err, ErrReserveUnmet) {
		t.Fatalf("prepare = %v, want ErrReserveUnmet", err)
	}
	if f.signer.seen != nil {
		t.Fatal("the key signed a fee the reserve cannot fund")
	}
}

// The overview's payable holds back what this gate does: the configured fee on every payout.
func TestThePayoutCeilingIsTheConfiguredFee(t *testing.T) {
	t.Parallel()
	networkID := uuid.New()
	ceilings := (&Worker{config: WorkerConfig{NetworkIDs: []uuid.UUID{networkID}, FeeDrops: 20}}).PayoutCeilings()
	ceiling, ok := ceilings[networkID]
	if !ok || len(ceilings) != 1 || ceiling.Fee.String() != "20" || ceiling.TokenFee.String() != "20" ||
		ceiling.LedgerFee.String() != "20" || ceiling.Floor != nil {
		t.Fatalf("ceilings = %+v, want the 20-drop fee on every payout and no configured floor", ceilings)
	}
	if (*Worker)(nil).PayoutCeilings() != nil {
		t.Fatal("a network without the lane has a ceiling")
	}
}
