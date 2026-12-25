package xrploutbound

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
)

// rippled with scripted answers per submit ("drop" or an engine result), then its sequence rule.
type scriptedNode struct {
	t         *testing.T
	f         *fixture
	signer    *sequencingSigner
	sequence  uint32
	validated int64
	answers   []string
	submitted []string
}

func (n *scriptedNode) AccountState(context.Context, string) (AccountState, error) {
	return AccountState{Sequence: n.sequence, ValidatedLedger: uint32(n.validated), BalanceDrops: 1_000_000_000}, nil
}

func (n *scriptedNode) NetworkReserve(context.Context) (NetworkReserve, error) {
	return NetworkReserve{BaseDrops: 10_000_000, IncrementDrops: 2_000_000}, nil
}

func (n *scriptedNode) Simulate(context.Context, map[string]any) (string, error) { return "", nil }

func (n *scriptedNode) Submit(_ context.Context, blob string) (SendOutcome, string, error) {
	fields, ok := n.signer.signed[blob]
	if !ok {
		n.t.Fatalf("submit of a blob this signer never produced")
	}
	if len(n.answers) > 0 {
		answer := n.answers[0]
		n.answers = n.answers[1:]
		n.submitted = append(n.submitted, fmt.Sprintf("%d:%s", fields.sequence, answer))
		if answer == "drop" {
			return SendAmbiguous, "", errors.New("connection reset before rippled answered")
		}
		outcome := classifyEngineResult(answer)
		return outcome, "", fmt.Errorf("XRPL submit was %s: %s", outcome, answer)
	}
	if fields.sequence != n.sequence {
		n.submitted = append(n.submitted, fmt.Sprintf("%d:terPRE_SEQ", fields.sequence))
		return SendAmbiguous, "", errors.New("XRPL submit was ambiguous: terPRE_SEQ")
	}
	n.submitted = append(n.submitted, fmt.Sprintf("%d:tesSUCCESS", fields.sequence))
	n.f.observeOutcomeAt(n.t, fields.hash, 12, true, n.validated+1)
	n.sequence++
	return SendAccepted, fields.hash, nil
}

// A payout re-signed below its dead sequence (tef, then tefMAX_LEDGER from a node ahead) re-signs at its live one.
func TestAPayoutLiveBelowADeadSigningResignsItsLiveSequence(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	a := f.withdrawalID
	b := f.seedWithdrawal(t)
	signer := &sequencingSigner{address: treasuryAddress, signed: map[string]signedFields{}}
	node := &scriptedNode{t: t, f: f, signer: signer, sequence: 10, validated: 1000,
		answers: []string{"drop", "tefINTERNAL", "tefMAX_LEDGER"}}
	worker, err := NewWorker(f.store, node, signer, WorkerConfig{
		Owner: "xrpl-worker", ProviderID: "rippled", NetworkIDs: []uuid.UUID{f.blockchainID},
		LeaseDuration: 5 * time.Minute, LedgerWindow: 20, FeeDrops: 12, RetryDelay: 0,
	})
	if err != nil {
		t.Fatalf("build the worker: %v", err)
	}
	ctx := context.Background()

	// a signs 10 and gets no answer; b signs 11 and is refused, keeping its holds.
	for cycle := 1; cycle <= 2; cycle++ {
		if err := worker.ProcessNext(ctx); err != nil {
			t.Fatalf("cycle %d: %v", cycle, err)
		}
	}
	// Both windows (1020) close unlanded; b re-signs at the lowest free sequence, 10, and meets tefMAX_LEDGER.
	f.ingestThrough(t, 1021)
	node.validated = 1022
	if err := worker.ProcessNext(ctx); err != nil {
		t.Fatalf("cycle 3: %v", err)
	}
	if got := fmt.Sprint(f.sequences(t, b)); got != "[10 11]" || f.statusOf(t, b) != "queued" {
		t.Fatalf("setup: b signed %s and is %s, want [10 11] and queued", got, f.statusOf(t, b))
	}
	attempts := f.attemptsOf(t, b)

	// The retry reads a later ledger, so its bytes differ from the live signing's.
	node.validated = 1023
	if err := worker.ProcessNext(ctx); err != nil {
		t.Fatalf("b's retry with its live signing at 10 open: %v (submits %v)", err, node.submitted)
	}
	if got := node.submitted[len(node.submitted)-1]; got != "10:tesSUCCESS" {
		t.Fatalf("b's retry sent %s, want its live sequence 10 accepted (submits %v)", got, node.submitted)
	}
	if got := f.attemptsOf(t, b); got != fmt.Sprint(mustAtoi(t, attempts)+1) {
		t.Fatalf("b spent attempts %s -> %s, want one for the one send", attempts, got)
	}
	f.drainSettlement(t)
	if got := f.statusOf(t, b); got != "confirmed" {
		t.Fatalf("b is %s, want confirmed at its live sequence (submits %v)", got, node.submitted)
	}
	if got := f.statusOf(t, a); got != "broadcast" {
		t.Fatalf("a is %s, want still parked on its unanswered send", got)
	}
}

func mustAtoi(t *testing.T, text string) int {
	t.Helper()
	var value int
	if _, err := fmt.Sscan(text, &value); err != nil {
		t.Fatalf("parse %q: %v", text, err)
	}
	return value
}
