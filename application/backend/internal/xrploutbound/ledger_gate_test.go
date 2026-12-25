package xrploutbound

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// An operator adjustment: postings never look at holds, so the ledger can fall below them.
func (f *fixture) adjust(t *testing.T, assetID uuid.UUID, direction, amount string) {
	t.Helper()
	mustExec(t, f.db, `
		WITH audit AS (
		    INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at)
		    VALUES (gen_random_uuid(), 'admin_user', 'operator@example.test', 'outbound.balance.adjustment',
		            'ledger_account', gen_random_uuid()::text, '{"safe":true}'::jsonb, now())
		    RETURNING id)
		INSERT INTO ledger_postings (
			id, ledger_account_id, blockchain_id, chain_asset_id, direction, amount,
			role, source_type, audit_event_id, created_by, effective_at)
		SELECT gen_random_uuid(), account.id, account.blockchain_id, account.chain_asset_id, ?, ?::numeric,
		       'adjustment', 'operator_adjustment', audit.id, 'operator@example.test', now()
		  FROM ledger_accounts AS account, audit
		 WHERE account.blockchain_id = ? AND account.chain_asset_id = ?`,
		direction, amount, f.blockchainID, assetID)
}

func (f *fixture) seedPayout(t *testing.T, amount string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id,
			amount, destination_type, destination_address,
			fee_policy, status, max_attempts, next_attempt_at,
			requested_by, created_at, updated_at, external_id
		) VALUES (?, ?, ?, ?::numeric, 'address', ?,
			'normal', 'queued', 10, now(), 'xrpl-test', now(), now(), gen_random_uuid()::text)`,
		id, f.blockchainID, f.assetID, amount, destinationAddress)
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
	t.Parallel()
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

		f.ingestThrough(t, closedAfter(1020))
		// The node has read the ledgers that closed the window: before them it cannot say whether the send applied.
		node.ledger = uint32(closedAfter(1020)) - 900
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
	t.Parallel()
	for name, debit := range map[string]string{
		// 1000 XRP less 995: short of the 12.5 payout.
		"debited below it": "995",
		// The fee holds the same account: one drop short of 12.5 XRP and its 12-drop fee.
		"a drop short of its fee": "987.499989",
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.adjust(t, f.assetID, "debit", debit)
			node := &reserveNode{balance: reserveBaseDrops + payoutDrops + testFeeDrops - 1}
			f.asRuntime(t, node, func(_ *Store, worker *Worker) {
				for cycle := range 2 {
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

// Never stricter than the reservation: exactly the principal and its fee is covered, so it waits for the treasury.
func TestALedgerHoldingExactlyThePayoutAndItsFeeWaitsForTheTreasury(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	// 1000 XRP less 987.499988: 12.5 and the 12-drop fee, nothing more.
	f.adjust(t, f.assetID, "debit", "987.499988")
	node := &reserveNode{balance: reserveBaseDrops + payoutDrops + testFeeDrops - 1}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		for cycle := range 2 {
			if err := worker.ProcessNext(context.Background()); err != nil {
				t.Fatalf("cycle %d: %v", cycle, err)
			}
		}
		f.assertWaiting(t, f.withdrawalID)
		node.balance++
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("a funded treasury: %v", err)
		}
	})
	if got := f.scalar(t, `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "broadcast/1" {
		t.Fatalf("once funded = %s, want broadcast/1", got)
	}
}

// The label names the gate's wait; a payout a drop short of its fee is not waiting for the treasury, whenever it is due.
func TestAPayoutShortOfItsFeeIsNeverMarkedAsWaitingForTheTreasury(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	// 1000 XRP less 987.499989: a drop short of the fixture's 12.5 and its fee, plenty for 1 XRP and its fee.
	f.adjust(t, f.assetID, "debit", "987.499989")
	mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp() + interval '1 hour'
		WHERE id = ?`, f.withdrawalID)
	small := f.seedPayout(t, "1")
	node := &reserveNode{balance: reserveBaseDrops + 1_000_000 + testFeeDrops - 1}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("a held-back cycle: %v", err)
		}
	})
	f.assertWaiting(t, small)
	if got := f.outcome(t, f.withdrawalID); got != "queued/0/-/-/0/0" {
		t.Fatalf("the payout short of its fee = %s, want queued/0/-/-/0/0", got)
	}
}

// A missing account reads as a shortfall, not as an error.
func TestLockAccountsLeavesOutAMissingAccount(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	lock := func(lease outbound.Lease) (accounts map[uuid.UUID]uuid.UUID, err error) {
		testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			err = runtime.Transaction(func(tx *gorm.DB) error {
				var lockErr error
				accounts, lockErr = outbound.LockAccounts(tx, lease, f.assetID)
				return lockErr
			})
		})
		return accounts, err
	}
	native := outbound.Lease{BlockchainID: f.blockchainID, ChainAssetID: f.assetID}
	if accounts, err := lock(native); err != nil || len(accounts) != 1 {
		t.Fatalf("LockAccounts = %v, %v, want the account", accounts, err)
	}

	unaccounted := outbound.Lease{BlockchainID: f.blockchainID, ChainAssetID: uuid.New()}
	accounts, err := lock(unaccounted)
	if err != nil {
		t.Fatalf("LockAccounts with no principal account = %v, want no error", err)
	}
	amount, _ := ledger.ParseExactAmount("1")
	if _, _, err := outbound.HoldsFor(accounts, unaccounted, amount, f.assetID, amount); !outbound.IsInsufficientBalance(err) {
		t.Fatalf("HoldsFor with no principal account = %v, want an insufficient balance", err)
	}
}

// A scanner fallen behind between the claim's gate and the reservation guard is back-pressure: refunded, paid later.
func TestAPayoutTheReservationGuardRefusesAfterItsClaimSpendsNoAttempt(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	stop := testutil.FallBehindAtReservation(t, f.db)
	node := &reserveNode{balance: 50_000_000}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		for cycle := range 3 {
			// The deferral reports the refusal; the row is what must say it waits.
			_ = worker.ProcessNext(context.Background())
			if got := f.outcome(t, f.withdrawalID); got != "queued/0/-/canonical_checkpoint_unavailable/0/0" {
				t.Fatalf("cycle %d = %s, want queued/0/-/canonical_checkpoint_unavailable/0/0", cycle, got)
			}
			f.due(t, f.withdrawalID)
		}
		stop()
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("once the guard admits it: %v", err)
		}
	})
	if got := f.scalar(t, `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "broadcast/1" {
		t.Fatalf("once the guard admits it = %s, want broadcast/1", got)
	}
	if node.submitted != 1 {
		t.Fatalf("submitted %d times, want 1", node.submitted)
	}
}

// Its own holds are released before it reserves again, so they never count against a re-sign.
func TestARejectedPayoutReSignsAgainstTheLedgerItAlreadyHolds(t *testing.T) {
	t.Parallel()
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
	// The ledger moved since, so the re-sign is new bytes.
	f.ingestThrough(t, 1001)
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
	t.Parallel()
	f := newFixture(t)
	uncovered := f.withdrawalID
	// 10 XRP left: the 12.5 payout is short, the 5 XRP one is not.
	f.adjust(t, f.assetID, "debit", "990")
	covered := f.seedPayout(t, "5")
	node := &reserveNode{readErr: fmt.Errorf(
		"%w: XRPL account_info failed: actNotFound (Account not found.)", ErrAccountNotFound)}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		for cycle := range 3 {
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

// A held-back code describes an unclaimed wait; a rejected send is a different reason to be queued.
func TestAHeldBackCodeDoesNotOutliveTheClaim(t *testing.T) {
	t.Parallel()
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
