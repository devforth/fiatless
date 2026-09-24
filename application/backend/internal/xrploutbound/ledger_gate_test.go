package xrploutbound

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
)

// An operator adjustment: postings never look at holds, so the ledger can fall below them.
func (f *fixture) adjust(t *testing.T, assetID uuid.UUID, direction, amount string) {
	t.Helper()
	mustExec(t, f.db, `
		WITH audit AS (
		    INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at)
		    VALUES (gen_random_uuid(), 'admin_user', 'operator@example.test', 'outbound.balance.adjustment',
		            'project_asset_account', gen_random_uuid()::text, '{"safe":true}'::jsonb, now())
		    RETURNING id)
		INSERT INTO project_asset_postings (
			id, project_asset_account_id, blockchain_id, chain_asset_id, direction, amount, raw_amount,
			role, source_type, audit_event_id, created_by, effective_at)
		SELECT gen_random_uuid(), account.id, account.blockchain_id, account.chain_asset_id, ?, ?::numeric, ?,
		       'adjustment', 'operator_adjustment', audit.id, 'operator@example.test', now()
		  FROM project_asset_accounts AS account, audit
		 WHERE account.blockchain_id = ? AND account.chain_asset_id = ?`,
		direction, amount, amount, f.blockchainID, assetID)
}

func (f *fixture) seedPayout(t *testing.T, amount string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, allowlist_revision,
			source, amount, raw_amount, destination_type, destination_address,
			fee_policy, status, max_attempts, next_attempt_at,
			requested_by, created_at, updated_at
		) VALUES (?, ?, ?, 1, 'treasury', ?::numeric, ?, 'address', ?,
			'normal', 'queued', 10, now(), 'xrpl-test', now(), now())`,
		id, f.blockchainID, f.assetID, amount, amount, destinationAddress)
	return id
}

// status/attempts/failure/last_error/active holds/intents
func (f *fixture) outcome(t *testing.T, withdrawalID uuid.UUID) string {
	t.Helper()
	return f.scalar(t, `
		SELECT status || '/' || attempt_count || '/' || COALESCE(failure_code, '-') || '/' ||
		       COALESCE(last_error, '-') || '/' ||
		       (SELECT count(*) FROM withdrawal_reservations WHERE withdrawal_id = w.id AND status = 'active') || '/' ||
		       (SELECT count(*) FROM signed_transaction_intents WHERE withdrawal_id = w.id)
		  FROM withdrawals AS w WHERE id = ?`, withdrawalID)
}

func (f *fixture) due(t *testing.T, withdrawalID uuid.UUID) {
	t.Helper()
	mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp() WHERE id = ?`, withdrawalID)
}

// The verdict's probe: a rejected send requeues with its holds, then an outside debit leaves the re-sign short.
func TestARejectedPayoutTheLedgerNoLongerCoversKeepsItsHoldsUntilItsSendIsProvablyAbsent(t *testing.T) {
	f := newFixture(t)
	execution := f.claim(t)
	prepared, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request(7, 1000))
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if _, err := f.store.Broadcast(context.Background(), prepared, 0,
		func(context.Context, string) (SendOutcome, string, error) {
			return SendRejected, "", errors.New("tefBAD_AUTH")
		}); err != nil {
		t.Fatalf("broadcast: %v", err)
	}
	if got := f.scalar(t, `SELECT status || '/' || attempt_count || '/' ||
		(SELECT count(*) FROM withdrawal_reservations WHERE withdrawal_id = w.id AND status = 'active')
		  FROM withdrawals AS w WHERE id = ?`, f.withdrawalID); got != "queued/1/2" {
		t.Fatalf("after the rejection status/attempts/holds = %s, want queued/1/2", got)
	}
	// 1000 XRP less 990: the 12.500012 still held is more than the ledger has.
	f.adjust(t, f.assetID, "debit", "990")

	// The reserve could fund it: only the ledger falls short.
	node := &reserveNode{balance: 50_000_000}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		f.due(t, f.withdrawalID)
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("a re-sign the ledger cannot cover: %v", err)
		}
		// The rejected send's window (ledger 1020) is still open: it could land, so its holds stay.
		if got := f.outcome(t, f.withdrawalID); got != "queued/2/-/insufficient_balance/2/1" {
			t.Fatalf("while the send could land = %s, want queued/2/-/insufficient_balance/2/1", got)
		}

		f.ingestThrough(t, 1020)
		f.due(t, f.withdrawalID)
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("a re-sign once the send is provably absent: %v", err)
		}
	})
	if got := f.outcome(t, f.withdrawalID); got != "failed/3/insufficient_balance/insufficient_balance/0/1" {
		t.Fatalf("once the send is provably absent = %s, want failed/3/insufficient_balance/insufficient_balance/0/1", got)
	}
	if got := f.scalar(t, `
		SELECT string_agg(purpose || ':' || release_reason_code, ',' ORDER BY purpose)
		  FROM withdrawal_reservations WHERE withdrawal_id = ? AND status = 'released'`,
		f.withdrawalID); got != "network_fee:insufficient_balance,principal:insufficient_balance" {
		t.Fatalf("released holds = %s, want both released as insufficient_balance", got)
	}
	if node.submitted != 0 || f.signer.seq != 1 {
		t.Fatalf("signed %d and submitted %d times, want only the first signing", f.signer.seq, node.submitted)
	}
}

// Held back means waiting for the treasury; a payout the ledger cannot cover waits for nothing.
func TestAPayoutTheLedgerCannotCoverFailsAtOnceWhileTheReserveIsShort(t *testing.T) {
	for name, shortfall := range map[string]func(f *fixture){
		// 1000 XRP less 995: short of the 12.5 payout.
		"debited below it": func(f *fixture) { f.adjust(t, f.assetID, "debit", "995") },
		// A frozen account's balance is nothing a reservation can take.
		"its account frozen": func(f *fixture) {
			mustExec(t, f.db, `
				UPDATE project_asset_accounts SET status = 'frozen', status_reason_code = 'operator_frozen',
				       lock_version = lock_version + 1, updated_at = clock_timestamp()
				 WHERE blockchain_id = ? AND chain_asset_id = ?`, f.blockchainID, f.assetID)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			shortfall(f)
			node := &reserveNode{balance: reserveBaseDrops + payoutDrops + testFeeDrops - 1}
			f.asRuntime(t, node, func(_ *Store, worker *Worker) {
				for cycle := 0; cycle < 2; cycle++ {
					if err := worker.ProcessNext(context.Background()); err != nil {
						t.Fatalf("cycle %d: %v", cycle, err)
					}
				}
			})
			if got := f.outcome(t, f.withdrawalID); got != "failed/1/insufficient_balance/insufficient_balance/0/0" {
				t.Fatalf("outcome = %s, want failed/1/insufficient_balance/insufficient_balance/0/0", got)
			}
			if f.signer.seq != 0 || node.submitted != 0 {
				t.Fatalf("signed %d and submitted %d for a payout the ledger cannot cover", f.signer.seq, node.submitted)
			}
		})
	}
}

// Its own holds are released before it reserves again, so they never count against a re-sign.
func TestARejectedPayoutReSignsAgainstTheLedgerItAlreadyHolds(t *testing.T) {
	f := newFixture(t)
	execution := f.claim(t)
	prepared, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request(7, 1000))
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if _, err := f.store.Broadcast(context.Background(), prepared, 0,
		func(context.Context, string) (SendOutcome, string, error) {
			return SendRejected, "", errors.New("tefBAD_AUTH")
		}); err != nil {
		t.Fatalf("broadcast: %v", err)
	}
	// 1000 XRP less 987.499988: exactly the 12.500012 the payout holds, so nothing beside it.
	f.adjust(t, f.assetID, "debit", "987.499988")
	node := &reserveNode{balance: 50_000_000}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("a re-sign against its own holds: %v", err)
		}
	})
	if got := f.outcome(t, f.withdrawalID); got != "broadcast/2/-/node_rejected/2/2" {
		t.Fatalf("outcome = %s, want broadcast/2/-/node_rejected/2/2", got)
	}
}

// An account never funded holds nothing, but that is no reason to keep a payout the ledger cannot cover.
func TestAnUnfundedTreasuryStillFailsAPayoutTheLedgerCannotCover(t *testing.T) {
	f := newFixture(t)
	uncovered := f.withdrawalID
	// 10 XRP left: the 12.5 payout is short, the 5 XRP one is not.
	f.adjust(t, f.assetID, "debit", "990")
	covered := f.seedPayout(t, "5")
	node := &reserveNode{readErr: fmt.Errorf(
		"%w: XRPL account_info failed: actNotFound (Account not found.)", ErrAccountNotFound)}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		for cycle := 0; cycle < 3; cycle++ {
			if err := worker.ProcessNext(context.Background()); err != nil {
				t.Fatalf("cycle %d: %v", cycle, err)
			}
		}
	})
	if got := f.outcome(t, uncovered); got != "failed/1/insufficient_balance/insufficient_balance/0/0" {
		t.Fatalf("the uncovered payout = %s, want failed/1/insufficient_balance/insufficient_balance/0/0", got)
	}
	if got := f.outcome(t, covered); got != "queued/0/-/"+reserveHeldBackCode+"/0/0" {
		t.Fatalf("the covered payout = %s, want queued/0/-/%s/0/0", got, reserveHeldBackCode)
	}
}

// The treasury's own line is the issued money it can pay: short of it, a payout waits unclaimed and named.
func TestAnIssuedPayoutTheTreasuryLineCannotCoverWaitsWithoutSpendingAnAttempt(t *testing.T) {
	f := newIssuedFixture(t, false)
	node := &issuedNode{
		// Reserve 10 + 2 XRP, 1 XRP above it: the issued fee fits, the 12.5 XRP native payout does not.
		account: AccountState{Sequence: 7, ValidatedLedger: 900, BalanceDrops: 13_000_000, OwnerCount: 1},
		line: TrustLine{
			Present: true, Balance: "9999999999999998", Limit: "20000000000000000",
			Authorized: true, ObservedLedger: 900,
		},
	}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		for cycle := 0; cycle < 3; cycle++ {
			if err := worker.ProcessNext(context.Background()); err != nil {
				t.Fatalf("an issued payout waiting on the treasury's line failed cycle %d: %v", cycle, err)
			}
		}
		if got := f.outcome(t, f.withdrawalID); got != "queued/0/-/treasury_funds_insufficient/0/0" {
			t.Fatalf("outcome = %s, want queued/0/-/treasury_funds_insufficient/0/0", got)
		}

		node.line.Balance = exactIssuedAmount
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("a funded line: %v", err)
		}
	})
	if got := f.scalar(t, `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "broadcast/1" {
		t.Fatalf("status/attempts after funding = %s, want broadcast/1", got)
	}
}

// Another in-flight issued payout's principal is money the line still shows but will not have.
func TestAnotherIssuedPayoutsHoldComesOffTheTreasuryLine(t *testing.T) {
	f := newIssuedFixture(t, false)
	f.payable(t)
	first := f.withdrawalID
	claimed := f.claimIssued(t)
	if _, err := f.prepare(t, claimed); err != nil {
		t.Fatalf("prepare the first issued payout: %v", err)
	}
	second := f.seedIssuedWithdrawal(t, "1")
	// Enough issued money for either payout, not for both.
	f.adjust(t, f.issuedAssetID, "credit", "1")
	node := &issuedNode{
		account: AccountState{Sequence: 8, ValidatedLedger: 900, BalanceDrops: 13_000_000, OwnerCount: 1},
		line: TrustLine{
			Present: true, Balance: exactIssuedAmount, Limit: "20000000000000000",
			Authorized: true, ObservedLedger: 900,
		},
	}
	f.asRuntime(t, node, func(store *Store, worker *Worker) {
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("a payout behind another's hold: %v", err)
		}
		if got := f.outcome(t, second); got != "queued/0/-/treasury_funds_insufficient/0/0" {
			t.Fatalf("the second payout = %s, want queued/0/-/treasury_funds_insufficient/0/0", got)
		}

		// The fence: a replica whose gate raced the first signing claims it anyway.
		execution, err := store.Claim(context.Background(), "other-replica",
			[]uuid.UUID{f.blockchainID}, 5*time.Minute)
		if err != nil || execution.Lease.WithdrawalID != second {
			t.Fatalf("claim ungated = %v, %v, want the waiting payout", execution, err)
		}
		f.signer.seen = nil
		if _, err := f.prepare(t, execution); !errors.Is(err, ErrIssuedFundsUnmet) {
			t.Fatalf("prepare = %v, want ErrIssuedFundsUnmet", err)
		}
		if f.signer.seen != nil {
			t.Fatal("the key signed a payout the line cannot fund")
		}
	})
	if got := f.outcome(t, first); got != "signing/1/-/-/2/1" {
		t.Fatalf("the first payout = %s, want signing/1/-/-/2/1", got)
	}
}

// The issuer creates its own currency: as the treasury it holds no line, and nothing holds its payouts back.
func TestATreasuryThatIssuesTheCurrencyIsNeverShortOfIt(t *testing.T) {
	f := newIssuedFixtureOf(t, treasuryAddress, false)
	node := &issuedNode{
		account: AccountState{Sequence: 7, ValidatedLedger: 900, BalanceDrops: 13_000_000, OwnerCount: 1},
		// Room at the destination; the issuer's own line is empty, as it always is.
		line: TrustLine{
			Present: true, Balance: "0", Limit: "20000000000000000",
			Authorized: true, ObservedLedger: 900,
		},
	}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("a payout of the treasury's own currency: %v", err)
		}
	})
	if got := f.outcome(t, f.withdrawalID); got != "broadcast/1/-/-/2/1" {
		t.Fatalf("outcome = %s, want broadcast/1/-/-/2/1", got)
	}
}

// Without an XRP account to hold the fee there is nothing to reserve against: a precondition, not a delivery.
func TestAnIssuedPayoutWithNoActiveXRPAccountFailsAsInsufficientBalance(t *testing.T) {
	f := newIssuedFixture(t, false)
	mustExec(t, f.db, `
		UPDATE project_asset_accounts SET status = 'frozen', status_reason_code = 'operator_frozen',
		       lock_version = lock_version + 1, updated_at = clock_timestamp()
		 WHERE blockchain_id = ? AND chain_asset_id = ?`, f.blockchainID, f.assetID)
	node := &issuedNode{
		account: AccountState{Sequence: 7, ValidatedLedger: 900, BalanceDrops: 50_000_000, OwnerCount: 1},
		line: TrustLine{
			Present: true, Balance: exactIssuedAmount, Limit: "20000000000000000",
			Authorized: true, ObservedLedger: 900,
		},
	}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("a payout with no XRP account: %v", err)
		}
	})
	if got := f.outcome(t, f.withdrawalID); got != "failed/1/insufficient_balance/insufficient_balance/0/0" {
		t.Fatalf("outcome = %s, want failed/1/insufficient_balance/insufficient_balance/0/0", got)
	}
	if f.signer.seen != nil {
		t.Fatal("the key signed a payout with no fee account")
	}
}

// A held-back code describes an unclaimed wait; a rejected send is a different reason to be queued.
func TestAHeldBackCodeDoesNotOutliveTheClaim(t *testing.T) {
	f := newFixture(t)
	node := &reserveNode{balance: reserveBaseDrops + payoutDrops + testFeeDrops - 1}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("a held-back cycle: %v", err)
		}
	})
	f.assertWaiting(t, f.withdrawalID)

	node.balance++
	f.asRuntime(t, &rejectingNode{reserveNode: node}, func(_ *Store, worker *Worker) {
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("a rejected send: %v", err)
		}
	})
	if got := f.outcome(t, f.withdrawalID); got != "queued/1/-/node_rejected/2/1" {
		t.Fatalf("after the rejection = %s, want queued/1/-/node_rejected/2/1", got)
	}
}

type rejectingNode struct{ *reserveNode }

func (n *rejectingNode) Submit(context.Context, string) (SendOutcome, string, error) {
	return SendRejected, "", errors.New("tefBAD_AUTH")
}
