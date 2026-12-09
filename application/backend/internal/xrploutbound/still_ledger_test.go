package xrploutbound

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/outbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A node whose validated ledger moves only when the test says so; its first submit meets tefMAX_LEDGER.
type stillLedgerNode struct {
	t          *testing.T
	f          *fixture
	signer     *sequencingSigner
	sequence   uint32
	validated  int64
	refuseNext bool
	submitted  []string
}

func (n *stillLedgerNode) AccountState(context.Context, string) (AccountState, error) {
	return AccountState{Sequence: n.sequence, ValidatedLedger: uint32(n.validated), BalanceDrops: 1_000_000_000}, nil
}

func (n *stillLedgerNode) NetworkReserve(context.Context) (NetworkReserve, error) {
	return NetworkReserve{BaseDrops: 10_000_000, IncrementDrops: 2_000_000}, nil
}

func (n *stillLedgerNode) TrustLine(context.Context, string, string, string) (TrustLine, error) {
	return TrustLine{}, errors.New("this lane pays XRP; no trust line is involved")
}

func (n *stillLedgerNode) Simulate(context.Context, map[string]any) (string, error) { return "", nil }

func (n *stillLedgerNode) Submit(_ context.Context, blob string) (SendOutcome, string, error) {
	fields, ok := n.signer.signed[blob]
	if !ok {
		n.t.Fatalf("submit of a blob this signer never produced")
	}
	if n.refuseNext {
		n.refuseNext = false
		n.submitted = append(n.submitted, fmt.Sprintf("%d:tefMAX_LEDGER", fields.sequence))
		return classifyEngineResult("tefMAX_LEDGER"), "", errors.New("XRPL submit was refused: tefMAX_LEDGER")
	}
	n.submitted = append(n.submitted, fmt.Sprintf("%d:tesSUCCESS", fields.sequence))
	n.f.observeOutcomeAt(n.t, fields.hash, 12, true, n.validated+1)
	n.sequence++
	return SendAccepted, fields.hash, nil
}

// XRPL-W11-C1: signing again at the live sequence in a ledger that has not moved gives the bytes the payout holds,
// which the network's byte key refused as a raw duplicate and charged an attempt per cycle. It waits, uncharged.
func TestASigningInALedgerThatHasNotMovedWaitsUncharged(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	signer := &sequencingSigner{fakeSigner: fakeSigner{address: treasuryAddress}, signed: map[string]signedFields{}}
	node := &stillLedgerNode{t: t, f: f, signer: signer, sequence: 10, validated: 1000, refuseNext: true}
	worker, err := NewWorker(f.store, node, signer, WorkerConfig{
		Owner: "xrpl-worker", ProviderID: "rippled", NetworkIDs: []uuid.UUID{f.blockchainID},
		LeaseDuration: 5 * time.Minute, LedgerWindow: 20, FeeDrops: 12, RetryDelay: 0,
	})
	if err != nil {
		t.Fatalf("build the worker: %v", err)
	}
	ctx := context.Background()
	// Signed at sequence 10 in ledger 1000; a node ahead of the one read refuses it, so the payout requeues.
	if err := worker.ProcessNext(ctx); err != nil {
		t.Fatalf("first cycle: %v", err)
	}
	if got := f.statusOf(t, f.withdrawalID) + "/" + f.attemptsOf(t, f.withdrawalID); got != "queued/1" {
		t.Fatalf("after the refused send the payout is %s, want queued/1", got)
	}
	for cycle := 2; cycle <= 6; cycle++ {
		if err := worker.ProcessNext(ctx); err != nil {
			t.Fatalf("cycle %d in a ledger that has not moved: %v", cycle, err)
		}
	}
	if got := f.scalar(t, `SELECT status || '/' || attempt_count || '/' || COALESCE(last_error, '-') || '/' ||
		(SELECT count(*) FROM signed_transaction_intents WHERE withdrawal_id = withdrawals.id)
		FROM withdrawals WHERE id = ?`, f.withdrawalID); got != "queued/1/validated_ledger_unchanged/1" {
		t.Fatalf("after five cycles in one ledger the payout is %s, want queued/1/validated_ledger_unchanged/1", got)
	}

	// The ledger moves: the next cycle signs anew at the same sequence, and that send lands.
	node.validated++
	if err := worker.ProcessNext(ctx); err != nil {
		t.Fatalf("cycle once the ledger moved: %v", err)
	}
	if got := fmt.Sprint(f.sequences(t, f.withdrawalID)); got != "[10 10]" {
		t.Fatalf("the payout signed at sequences %s, want [10 10]", got)
	}
	if got := f.statusOf(t, f.withdrawalID); got != "broadcast" || strings.Join(node.submitted, ",") !=
		"10:tefMAX_LEDGER,10:tesSUCCESS" {
		t.Fatalf("the payout is %s after submits %v, want broadcast after one refusal and one success",
			got, node.submitted)
	}
}

// The sequence lock waits out the cycle's deadline, as a slow database does.
func (f *fixture) cutAtTheSequenceLock(t *testing.T) {
	t.Helper()
	if err := f.db.Callback().Raw().Before("gorm:raw").Register("test:cut-at-the-sequence-lock", func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), "pg_advisory_xact_lock") {
			<-tx.Statement.Context.Done()
		}
	}); err != nil {
		t.Fatal(err)
	}
}

// A cycle its deadline cut before signing finished signed nothing: the claim goes back with its attempt refunded.
func TestACutXRPLSigningSpendsNoAttempt(t *testing.T) {
	f := newFixture(t)
	signer := &sequencingSigner{fakeSigner: fakeSigner{address: treasuryAddress}, signed: map[string]signedFields{}}
	node := &stillLedgerNode{t: t, f: f, signer: signer, sequence: 10, validated: 1000}
	worker, err := NewWorker(f.store, node, signer, WorkerConfig{
		Owner: "xrpl-worker", ProviderID: "rippled", NetworkIDs: []uuid.UUID{f.blockchainID},
		LeaseDuration: 5 * time.Minute, LedgerWindow: 20, FeeDrops: 12, RetryDelay: 0,
	})
	if err != nil {
		t.Fatalf("build the worker: %v", err)
	}
	f.cutAtTheSequenceLock(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err = worker.ProcessNext(ctx)
	if !errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "defer the claim") {
		t.Fatalf("the cut cycle = %v, want its deadline and a deferred claim", err)
	}
	if got := f.scalar(t, `SELECT status || '/' || COALESCE(lease_owner, '-') || '/' || COALESCE(last_error, '-') ||
		'/' || attempt_count FROM withdrawals WHERE id = ?`, f.withdrawalID); got != "queued/-/signing_interrupted/0" {
		t.Fatalf("the payout is %s, want queued/-/signing_interrupted/0", got)
	}
}

// A signing that committed though its cycle never learned it: the cut's deferral refuses it, so it waits for the
// window's proof; the lane's own release lets the next claim sign only at the same sequence, so one of them lands.
func TestAnXRPLSigningThatCommittedUnseenIsNeverSignedAtAnotherSequence(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	execution, err := f.store.Claim(context.Background(), "worker-1", []uuid.UUID{f.blockchainID}, time.Minute)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if _, err := f.store.PrepareSignedTransaction(context.Background(), execution.Lease, f.signer,
		f.request(7, 1000)); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if err := f.store.lane.DeferUnsignedClaim(context.Background(), execution.Lease, 0,
		outbound.SigningInterruptedCode); !errors.Is(err, outbound.ErrClaimSigned) {
		t.Fatalf("deferring a claim whose signing committed = %v, want ErrClaimSigned", err)
	}
	if got := f.statusOf(t, f.withdrawalID) + "/" + f.attemptsOf(t, f.withdrawalID); got != "signing/1" {
		t.Fatalf("the payout is %s, want signing/1 for the window's proof", got)
	}
	if err := f.store.ReleaseClaim(context.Background(), execution.Lease, 0, "signing_failed"); err != nil {
		t.Fatalf("release: %v", err)
	}
	again, err := f.store.Claim(context.Background(), "worker-2", []uuid.UUID{f.blockchainID}, time.Minute)
	if err != nil {
		t.Fatalf("claim again: %v", err)
	}
	if _, err := f.store.PrepareSignedTransaction(context.Background(), again.Lease, f.signer,
		f.request(9, 1001)); err != nil {
		t.Fatalf("prepare again: %v", err)
	}
	if got := fmt.Sprint(f.sequences(t, f.withdrawalID)); got != "[7 7]" {
		t.Fatalf("the payout signed at sequences %s, want [7 7]: two sequences could both land", got)
	}
}
