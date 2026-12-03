package xrploutbound

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
)

// Round 29: account_info's ledger_index of 4,000,000,000 against a scanner at 1,000 signed a payment valid for
// centuries. The window now starts at the node's ledger only within MaxLedgerLead of the scanner's, else nothing signs.
func TestASigningWindowNeverStartsFarPastTheScannersLedger(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		node uint32
		// 0: refused
		lastLedger uint32
	}{
		{"four billion", 4_000_000_000, 0},
		{"one past the lead", 1000 + MaxLedgerLead + 1, 0},
		{"at the lead", 1000 + MaxLedgerLead, 1000 + MaxLedgerLead + 20},
		{"at the scanner", 1000, 1020},
		{"behind the scanner", 900, 1020},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			execution := f.claim(t)
			prepared, err := f.store.PrepareSignedTransaction(
				context.Background(), execution.Lease, f.signer, f.request(7, tc.node))
			if tc.lastLedger == 0 {
				if !errors.Is(err, ErrLedgerAheadOfScanner) || f.signer.seq != 0 {
					t.Fatalf("a node at %d against a scanner at 1000 = %v after %d signings, want refused unsigned",
						tc.node, err, f.signer.seq)
				}
				if got := f.scalar(t, `SELECT count(*)::text FROM signed_transaction_intents WHERE withdrawal_id = ?`,
					f.withdrawalID); got != "0" {
					t.Fatalf("%s intents held a sequence", got)
				}
				return
			}
			if err != nil || prepared.LastLedgerSequence != tc.lastLedger {
				t.Fatalf("signed until %d (%v), want %d", prepared.LastLedgerSequence, err, tc.lastLedger)
			}
			if got := f.scalar(t, `SELECT xrpl_last_ledger_sequence::text FROM signed_transaction_intents
				 WHERE withdrawal_id = ?`, f.withdrawalID); got != strconv.FormatUint(uint64(tc.lastLedger), 10) {
				t.Fatalf("the recorded window ends at ledger %s, want the %d signed", got, tc.lastLedger)
			}
		})
	}
}

// No scanner ledger to count from is the same wait, never a failed signing, whatever the node answers.
func TestASigningWindowWaitsWhileItsNetworkHasNoScannerLedger(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for _, node := range []uint32{5, 1000} {
		if _, err := WindowStart(f.db, uuid.New(), node); !errors.Is(err, ErrLedgerAheadOfScanner) {
			t.Fatalf("a node at %d on a network with no checkpoint = %v, want the scanner's wait", node, err)
		}
	}
}

// The reviewer's withheld payment: signed at the lead's edge, it is provably absent once the scanner reads past its
// window, so its sequence is free again instead of held until ledger 4,000,000,020.
func TestAWithheldPaymentIsProvablyAbsentOnceTheScannerReadsPastItsWindow(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	execution := f.claim(t)
	prepared, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request(7, 1000+MaxLedgerLead))
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if _, err := f.store.Broadcast(context.Background(), prepared, time.Second,
		func(context.Context, string) (SendOutcome, string, error) {
			return SendAccepted, prepared.TxHash, nil
		}); err != nil {
		t.Fatalf("broadcast: %v", err)
	}
	f.ingestThrough(t, closedAfter(int64(prepared.LastLedgerSequence))-1)
	if got := f.provablyAbsent(t); got != "false" {
		t.Fatalf("provably absent = %s inside the window", got)
	}
	f.ingestThrough(t, closedAfter(int64(prepared.LastLedgerSequence)))
	if got := f.provablyAbsent(t); got != "true" {
		t.Fatalf("provably absent = %s once the scanner read past ledger %d", got, prepared.LastLedgerSequence)
	}
}

type leadingNode struct {
	reserveNode
	validated uint32
}

func (n *leadingNode) AccountState(ctx context.Context, address string) (AccountState, error) {
	state, err := n.reserveNode.AccountState(ctx, address)
	state.ValidatedLedger = n.validated
	return state, err
}

func (n *leadingNode) TrustLine(context.Context, string, string, string) (TrustLine, error) {
	return TrustLine{Present: true, Balance: "1", Limit: "10", ObservedLedger: n.validated}, nil
}

// Back-pressure: the payout waits queued, unclaimed, and no cycle fails, then goes out once the node and the scanner
// agree again. Nothing the far node said is recorded: the forward-only readings would have stayed at its ledger.
func TestAPayoutWaitsUnchargedWhileItsNodeIsFarPastTheScanner(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	node := &leadingNode{reserveNode: reserveNode{balance: 50_000_000}, validated: 4_000_000_000}
	recorded := func() string {
		return f.scalar(t, `SELECT (SELECT COALESCE(max(observed_ledger), 0) FROM xrpl_account_reserves
		         WHERE blockchain_id = ?) || '/' ||
		       (SELECT COALESCE(max(position), 0) FROM treasury_custody WHERE blockchain_id = ?)`,
			f.blockchainID, f.blockchainID)
	}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		for cycle := 0; cycle < 3; cycle++ {
			if err := worker.ProcessNext(context.Background()); err != nil {
				t.Fatalf("cycle %d failed: %v", cycle, err)
			}
			if got := f.outcome(t, f.withdrawalID); got != "queued/0/-/canonical_checkpoint_unavailable/0/0" {
				t.Fatalf("cycle %d = %s, want queued/0/-/canonical_checkpoint_unavailable/0/0", cycle, got)
			}
			if got := recorded(); got != "0/0" {
				t.Fatalf("cycle %d recorded readings at %s", cycle, got)
			}
			f.due(t, f.withdrawalID)
		}
		node.validated = 1001
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("once the node is back: %v", err)
		}
	})
	if got := f.scalar(t, `SELECT w.status || '/' || w.attempt_count || '/' || intent.xrpl_last_ledger_sequence
		  FROM withdrawals AS w JOIN signed_transaction_intents AS intent ON intent.withdrawal_id = w.id
		 WHERE w.id = ?`, f.withdrawalID); got != "broadcast/1/1021" {
		t.Fatalf("once the node is back = %s, want broadcast/1/1021", got)
	}
	if got := recorded(); got != "1001/1001" {
		t.Fatalf("readings at %s once the node is back, want 1001/1001", got)
	}
}

// Rewinds the scanner between the treasury read and the signing.
type rewindingNode struct {
	leadingNode
	rewind func()
}

func (n *rewindingNode) Simulate(context.Context, map[string]any) (string, error) {
	n.rewind()
	return "", nil
}

// A node that agreed with the scanner at the read and not at the signing is the same back-pressure: refunded.
func TestAScannerThatMovesBackUnderASigningSpendsNoAttempt(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	node := &rewindingNode{leadingNode: leadingNode{reserveNode: reserveNode{balance: 50_000_000}, validated: 1000},
		rewind: func() { f.ingestThrough(t, 900) }}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("the cycle failed: %v", err)
		}
	})
	if got := f.outcome(t, f.withdrawalID); got != "queued/0/-/canonical_checkpoint_unavailable/0/0" {
		t.Fatalf("outcome = %s, want queued/0/-/canonical_checkpoint_unavailable/0/0", got)
	}
}

// A trust line read far past the scanner is refused before the forward-only row could hold it there.
func TestATrustLineReadFarPastTheScannerIsNotRecorded(t *testing.T) {
	t.Parallel()
	f := newIssuedFixture(t, false)
	node := &leadingNode{validated: 4_000_000_000}
	if _, err := observeLine(context.Background(), f.store, node, f.blockchainID, f.issuedAssetID,
		treasuryAddress, "USD", issuerAddress); !errors.Is(err, ErrLedgerAheadOfScanner) {
		t.Fatalf("a line read at ledger 4,000,000,000 = %v, want refused", err)
	}
	node.validated = 1000
	if _, err := observeLine(context.Background(), f.store, node, f.blockchainID, f.issuedAssetID,
		treasuryAddress, "USD", issuerAddress); err != nil {
		t.Fatalf("a line read at the scanner's ledger: %v", err)
	}
	if got := f.scalar(t, `SELECT string_agg(observed_ledger::text, ',') FROM xrpl_trust_lines WHERE blockchain_id = ?`,
		f.blockchainID); got != "1000" {
		t.Fatalf("trust lines recorded at %s, want 1000 alone", got)
	}
}
