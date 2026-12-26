package xrploutbound

// A ledger list that drops a payment hides a payout the treasury
// made, the absence proof passes on it, and the re-sign at the node's next sequence paid it twice. Now a payout whose
// send the scanner never saw land, while the treasury used that send's sequence and nothing recorded did, is set
// aside with its holds for an operator: never signed again, failed or freed.

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/ops/opstest"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
)

// treasuryAt answers account_info for the treasury at the next sequence and the validated ledger given.
func treasuryAt(sequence uint32, ledger int64) func(context.Context, string) (AccountState, error) {
	return func(_ context.Context, address string) (AccountState, error) {
		if address != treasuryAddress {
			return AccountState{}, fmt.Errorf("asked for %s, not the treasury", address)
		}
		return AccountState{Sequence: sequence, ValidatedLedger: uint32(ledger), BalanceDrops: 1_000_000_000}, nil
	}
}

func (f *fixture) heldState(t *testing.T, withdrawalID uuid.UUID) string {
	t.Helper()
	return f.scalar(t, `
		SELECT status || ' ' || COALESCE(failure_code, '-') || ' holds=' ||
		       (SELECT count(*) FROM withdrawal_reservations WHERE withdrawal_id = w.id AND status = 'active') ||
		       ' cases=' || COALESCE((
		           SELECT string_agg(status || ':' || reason_code ||
		                             COALESCE(NULLIF(' asks:' || attention_reason_code, ' asks:' || reason_code), ''),
		                             ',' ORDER BY created_at)
		             FROM outbound_reconciliation_cases WHERE withdrawal_id = w.id), 'none')
		  FROM withdrawals AS w WHERE id = ?`, withdrawalID)
}

// Another payout's send at sequence 7, signed once the first payout's window had closed.
func (f *fixture) signAtSevenAfterTheWindow(t *testing.T) PreparedTransaction {
	t.Helper()
	f.seedWithdrawal(t)
	execution := f.claim(t)
	prepared, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request(7, uint32(closedAfter(1020))))
	if err != nil {
		t.Fatalf("sign the other payout: %v", err)
	}
	if prepared.AccountSequence != 7 {
		t.Fatalf("the other payout signed sequence %d, want the freed 7", prepared.AccountSequence)
	}
	if _, err := f.store.Broadcast(context.Background(), prepared, 0,
		func(context.Context, string) (SendOutcome, string, error) { return SendAccepted, "rippled-1", nil }); err != nil {
		t.Fatalf("send the other payout: %v", err)
	}
	return prepared
}

func TestAPayoutWhoseSequenceTheTreasuryUsedUnseenIsHeldForAnOperator(t *testing.T) {
	t.Parallel()
	closed := closedAfter(1020)
	const (
		requeued = "queued - holds=0 cases=none"
		held     = "queued - holds=2 cases=operator_attention:" + sequenceUsedUnseenCode
		waits    = "broadcast - holds=2 cases=none"
	)
	for _, c := range []struct {
		name     string
		treasury func(context.Context, string) (AccountState, error)
		other    func(*testing.T, *fixture)
		want     string
	}{
		{"the treasury still waits at its sequence", treasuryAt(7, closed), nil, requeued},
		{"the treasury used it and nothing recorded did", treasuryAt(8, closed), nil, held},
		{"another payout's send that landed used it", treasuryAt(8, closed), func(t *testing.T, f *fixture) {
			other := f.signAtSevenAfterTheWindow(t)
			f.observeOutcomeAt(t, other.TxHash, other.FeeDrops, true, closed+1)
		}, requeued},
		{"another payout's send there may still land", treasuryAt(8, closed), func(t *testing.T, f *fixture) {
			f.signAtSevenAfterTheWindow(t)
		}, waits},
		{"the node answered from before the window closed", treasuryAt(7, 1019), nil, waits},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			f.park(t)
			f.ingestThrough(t, closed)
			if c.other != nil {
				c.other(t, f)
			}
			err := f.store.Recover(context.Background(), "recovery-1", []uuid.UUID{f.blockchainID}, 0, c.treasury)
			if c.want == waits && !errors.Is(err, ErrNothingToRecover) || c.want != waits && err != nil {
				t.Fatalf("recover: %v", err)
			}
			if got := f.heldState(t, f.withdrawalID); got != c.want {
				t.Fatalf("the payout is %s, want %s", got, c.want)
			}
		})
	}
}

// Before: the send that used the sequence may have paid the held payout, so approved after a restore it was signed again.
// The accept leaves the payout, its holds and its case to the person who ends it.
func TestTheAcceptLeavesAHeldSequencesPayoutToItsPerson(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.park(t)
	f.ingestThrough(t, closedAfter(1020))
	if err := f.store.Recover(context.Background(), "recovery-1", []uuid.UUID{f.blockchainID}, 0,
		treasuryAt(8, closedAfter(1020))); err != nil {
		t.Fatalf("hold: %v", err)
	}
	restored := f.restoredAt(t, testutil.Dump(t, f.db), f.now(t))
	restored.accept(t)
	if got := restored.heldState(t, f.withdrawalID); got !=
		"queued - holds=2 cases=operator_attention:"+sequenceUsedUnseenCode {
		t.Fatalf("after the accept the held payout is %s", got)
	}
}

// Nothing but a person ends the hold: no pass, claim or wait touches the held payout, and once they say it was not paid
// its money and its case go.
func TestAHeldSequenceHoldsThePayoutUntilAPersonEndsIt(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.park(t)
	f.ingestThrough(t, closedAfter(1020))
	if err := f.store.Recover(context.Background(), "recovery-1", []uuid.UUID{f.blockchainID}, 0,
		treasuryAt(8, closedAfter(1020))); err != nil {
		t.Fatalf("hold: %v", err)
	}
	// Set aside, it is no stranded payout, no claim's and no wait's.
	if err := f.store.Recover(context.Background(), "recovery-1", []uuid.UUID{f.blockchainID}, 0,
		treasuryAt(8, closedAfter(1020))); !errors.Is(err, ErrNothingToRecover) {
		t.Fatalf("a second pass over the held payout = %v, want ErrNothingToRecover", err)
	}
	if _, err := f.store.Claim(context.Background(), "worker-1", []uuid.UUID{f.blockchainID}, time.Minute); !errors.Is(err, ErrNoWork) {
		t.Fatalf("claim of the held payout = %v, want ErrNoWork", err)
	}
	if err := f.store.markWaiting(context.Background(), []uuid.UUID{f.blockchainID}, feeFloorHeldBackCode); err != nil {
		t.Fatal(err)
	}
	if got := f.scalar(t, `SELECT last_error FROM withdrawals WHERE id = ?`, f.withdrawalID); got != sequenceUsedUnseenCode {
		t.Fatalf("the held payout names %q", got)
	}
	if failed, err := opstest.Fail(t, f.db, f.withdrawalID); err != nil || failed.ReleasedHolds != 2 {
		t.Fatalf("It was not paid = %+v, %v; want the held payout failed", failed, err)
	}
	if got := f.heldState(t, f.withdrawalID); got != "failed "+ops.OperatorFailedCode+" holds=0 cases=cancelled:"+
		sequenceUsedUnseenCode {
		t.Fatalf("the ended payout is %s", got)
	}
}

// rippled reduced to sequence rules, whose ledger answers leave out the payments named in unseen (by the order they
// applied, from 1): the scanner reads past their ledgers without them, as when a list drops its last transaction.
type unseenLandingNode struct {
	*simulatedNode
	unseen  map[int]bool
	applied []string
}

func (n *unseenLandingNode) Submit(ctx context.Context, blob string) (SendOutcome, string, error) {
	fields, ok := n.signer.signed[blob]
	if !ok || fields.sequence != n.sequence {
		return n.simulatedNode.Submit(ctx, blob)
	}
	n.applied = append(n.applied, fmt.Sprintf("seq %d", fields.sequence))
	n.included++
	if !n.unseen[len(n.applied)] {
		n.f.observeOutcomeAt(n.t, fields.hash, n.fee, true, n.validated+int64(n.included))
	}
	n.sequence++
	return SendAccepted, fields.hash, nil
}

func TestAPayoutWhoseLedgerWasReadWithoutItIsHeldNotPaidAgain(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		// Payouts in signing order; their sequences are 10, 11, ...
		payouts     int
		unseen      map[int]bool
		maxAttempts int
		want        []string
	}{
		{"its only payment", 1, map[int]bool{1: true}, 10,
			[]string{"queued - holds=2 cases=operator_attention:" + sequenceUsedUnseenCode}},
		{"on its last attempt", 1, map[int]bool{1: true}, 1,
			[]string{"queued - holds=2 cases=operator_attention:" + sequenceUsedUnseenCode}},
		{"the ledger's last of two", 2, map[int]bool{2: true}, 10, []string{
			"confirmed - holds=0 cases=none", "queued - holds=2 cases=operator_attention:" + sequenceUsedUnseenCode}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			payouts := []uuid.UUID{f.withdrawalID}
			for len(payouts) < c.payouts {
				payouts = append(payouts, f.seedWithdrawal(t))
			}
			mustExec(t, f.db, `UPDATE withdrawals SET max_attempts = ?, updated_at = clock_timestamp()
				WHERE blockchain_id = ?`, c.maxAttempts, f.blockchainID)
			signer := &sequencingSigner{address: treasuryAddress, signed: map[string]signedFields{}}
			node := &unseenLandingNode{unseen: c.unseen, simulatedNode: &simulatedNode{
				t: t, f: f, signer: signer, sequence: 10, validated: 1000, fee: 12,
			}}
			worker, err := NewWorker(f.store, node, signer, WorkerConfig{
				Owner: "xrpl-worker", ProviderID: "rippled", NetworkIDs: []uuid.UUID{f.blockchainID},
				LeaseDuration: 5 * time.Minute, LedgerWindow: 20, FeeDrops: 12,
			})
			if err != nil {
				t.Fatalf("build the worker: %v", err)
			}
			for cycle := 1; cycle <= 4; cycle++ {
				f.signAndSendQueued(t, worker)
				f.drainSettlement(t)
				f.closeOldestWindow(t, node.simulatedNode)
				f.drainRecovery(t, node)
			}
			if len(node.applied) != c.payouts {
				t.Fatalf("the ledger applied %v for %d payouts", node.applied, c.payouts)
			}
			for index, payout := range payouts {
				if got := f.heldState(t, payout); got != c.want[index] {
					t.Fatalf("payout %d is %s, want %s", index+1, got, c.want[index])
				}
			}
		})
	}
}

// The claim checks too: a rejected send's window that closes while its payout waits queued is no stranded payout.
func TestAQueuedPayoutWhoseSequenceTheTreasuryUsedIsHeldAtItsClaim(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name               string
		sequence           uint32
		ledger             int64
		state, lastError   string
		attempts, signings string
	}{
		{"the treasury used it", 8, closedAfter(1020) + 1,
			"queued - holds=2 cases=operator_attention:" + sequenceUsedUnseenCode, sequenceUsedUnseenCode, "2", "1"},
		{"the node answers from before its window closed", 7, 1019,
			"queued - holds=2 cases=none", "canonical_checkpoint_unavailable", "1", "1"},
		{"the treasury still waits at its sequence", 7, closedAfter(1020) + 1,
			"broadcast - holds=2 cases=none", "node_rejected", "2", "2"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			execution := f.claim(t)
			prepared, err := f.store.PrepareSignedTransaction(
				context.Background(), execution.Lease, f.signer, f.request(7, 1000))
			if err != nil {
				t.Fatalf("sign: %v", err)
			}
			if _, err := f.store.Broadcast(context.Background(), prepared, 0,
				func(context.Context, string) (SendOutcome, string, error) {
					return SendRejected, "", errors.New("tefPAST_SEQ")
				}); err != nil {
				t.Fatalf("send: %v", err)
			}
			f.ingestThrough(t, closedAfter(1020))
			node := &simulatedNode{t: t, f: f, signer: &sequencingSigner{fakeSigner: *f.signer,
				signed: map[string]signedFields{}}, sequence: c.sequence, validated: c.ledger, fee: 12}
			worker, err := NewWorker(f.store, node, node.signer, WorkerConfig{
				Owner: "xrpl-worker", ProviderID: "rippled", NetworkIDs: []uuid.UUID{f.blockchainID},
				LeaseDuration: 5 * time.Minute, LedgerWindow: 20, FeeDrops: 12,
			})
			if err != nil {
				t.Fatalf("build the worker: %v", err)
			}
			if err := worker.ProcessNext(context.Background()); err != nil {
				t.Fatalf("process: %v", err)
			}
			got := fmt.Sprintf("%s | %s | %s | %s", f.heldState(t, f.withdrawalID),
				f.scalar(t, `SELECT COALESCE(last_error, '-') FROM withdrawals WHERE id = ?`, f.withdrawalID),
				f.attemptsOf(t, f.withdrawalID),
				f.scalar(t, `SELECT count(*)::text FROM signed_transaction_intents WHERE withdrawal_id = ?`, f.withdrawalID))
			if want := fmt.Sprintf("%s | %s | %s | %s", c.state, c.lastError, c.attempts, c.signings); got != want {
				t.Fatalf("the payout is %s, want %s", got, want)
			}
		})
	}
}
