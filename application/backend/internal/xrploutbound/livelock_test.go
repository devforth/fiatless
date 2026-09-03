package xrploutbound

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
)

// sequencingSigner is fakeSigner plus a memory of which sequence and hash each
// blob carries, so the simulated node can decode a submitted blob the way
// rippled does.
type sequencingSigner struct {
	fakeSigner
	signed map[string]signedFields
}

type signedFields struct {
	sequence uint32
	hash     string
}

func (s *sequencingSigner) Sign(payment map[string]any) (string, string, error) {
	blob, hash, err := s.fakeSigner.Sign(payment)
	if err != nil {
		return "", "", err
	}
	s.signed[blob] = signedFields{
		sequence: payment["Sequence"].(uint32), hash: NormalizeHash(hash),
	}
	return blob, hash, nil
}

// simulatedNode is rippled reduced to what this lane reads from it — the
// account's next sequence and the validated ledger — plus the one rule the
// defect turns on: a transaction whose sequence is ahead of the account's is
// answered terPRE_SEQ, and in the worst case modelled here it never applies.
type simulatedNode struct {
	t         *testing.T
	f         *fixture
	signer    *sequencingSigner
	sequence  uint32 // account_info: the next sequence the account accepts
	validated int64  // account_info: the validated ledger index
	fee       int64
	dropNext  bool // the next submit never reaches rippled: no answer, nothing queued
	included  int
	submitted []string
}

func (n *simulatedNode) AccountState(context.Context, string) (AccountState, error) {
	state := AccountState{
		Sequence: n.sequence, ValidatedLedger: uint32(n.validated),
		BalanceDrops: 1_000_000_000,
	}
	// Each signing reads a later validated ledger, as it would seconds apart
	// on the network, so no two windows close on the same ledger.
	n.validated++
	return state, nil
}

func (n *simulatedNode) NetworkReserve(context.Context) (NetworkReserve, error) {
	return NetworkReserve{BaseDrops: 10_000_000, IncrementDrops: 2_000_000}, nil
}

func (n *simulatedNode) TrustLine(context.Context, string, string, string) (TrustLine, error) {
	return TrustLine{}, errors.New("this lane pays XRP; no trust line is involved")
}

func (n *simulatedNode) Submit(_ context.Context, blob string) (SendOutcome, string, error) {
	fields, ok := n.signer.signed[blob]
	if !ok {
		n.t.Fatalf("submit of a blob this signer never produced: %q", blob)
	}
	record := func(result string) {
		n.submitted = append(n.submitted, fmt.Sprintf("%d:%s", fields.sequence, result))
	}
	if n.dropNext {
		n.dropNext = false
		record("dropped")
		return SendAmbiguous, "", errors.New("connection reset before rippled answered")
	}
	switch {
	case fields.sequence == n.sequence:
		record("tesSUCCESS")
		n.included++
		n.f.observeOutcomeAt(n.t, fields.hash, n.fee, true, n.validated+int64(n.included))
		n.sequence++
		return SendAccepted, fields.hash, nil
	case fields.sequence > n.sequence:
		// A real rippled holds this for a few ledgers and retries it; the
		// worst case is that the hole ahead of it is never filled in time and
		// it is dropped, so that is what happens here.
		record("terPRE_SEQ")
		return classifyEngineResult("terPRE_SEQ"), "", errors.New("XRPL submit was ambiguous: terPRE_SEQ")
	default:
		record("tefPAST_SEQ")
		return classifyEngineResult("tefPAST_SEQ"), "", errors.New("XRPL submit was ambiguous: tefPAST_SEQ")
	}
}

func (f *fixture) statusOf(t *testing.T, withdrawalID uuid.UUID) string {
	t.Helper()
	return f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`, withdrawalID)
}

func (f *fixture) attemptsOf(t *testing.T, withdrawalID uuid.UUID) string {
	t.Helper()
	return f.scalar(t, `SELECT attempt_count::text FROM withdrawals WHERE id = ?`, withdrawalID)
}

// signAndSendQueued runs the broadcast loop until nothing on the network is
// claimable, bounded so a lane that keeps releasing its claim cannot spin.
func (f *fixture) signAndSendQueued(t *testing.T, worker *Worker) {
	t.Helper()
	for pass := 0; pass < 4; pass++ {
		if f.scalar(t, `
			SELECT count(*)::text FROM withdrawals
			 WHERE blockchain_id = ? AND status = 'queued'
			   AND attempt_count < max_attempts`, f.blockchainID) == "0" {
			return
		}
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("sign and send: %v", err)
		}
	}
	t.Fatal("queued withdrawals did not drain in four passes")
}

// closeOldestWindow is the scanner reading exactly past the oldest open
// LastLedgerSequence, so windows close one at a time and in signing order.
func (f *fixture) closeOldestWindow(t *testing.T, node *simulatedNode) {
	t.Helper()
	var oldest *int64
	if err := f.db.Raw(`
		SELECT min(intent.last_ledger_sequence)
		  FROM xrpl_transaction_intents AS intent
		 WHERE intent.blockchain_id = ?
		   AND intent.last_ledger_sequence >= (
		       SELECT checkpoint.next_position FROM chain_sync_checkpoints AS checkpoint
		        WHERE checkpoint.blockchain_id = intent.blockchain_id
		          AND checkpoint.stream = 'live:xrpl:canonical:v1')
	`, f.blockchainID).Row().Scan(&oldest); err != nil {
		t.Fatalf("find the oldest open window: %v", err)
	}
	if oldest == nil {
		return
	}
	f.ingestThrough(t, *oldest)
	if node.validated <= *oldest {
		node.validated = *oldest + 1
	}
}

func (f *fixture) drainRecovery(t *testing.T) {
	t.Helper()
	for {
		err := f.store.Recover(context.Background(), "recovery-1",
			[]uuid.UUID{f.blockchainID}, 0)
		if errors.Is(err, ErrNothingToRecover) {
			return
		}
		if err != nil {
			t.Fatalf("recover: %v", err)
		}
	}
}

func (f *fixture) drainSettlement(t *testing.T) {
	t.Helper()
	for {
		err := f.store.SettleNext(context.Background(), "settler-1")
		if errors.Is(err, ErrNothingToSettle) {
			return
		}
		if err != nil {
			t.Fatalf("settle: %v", err)
		}
	}
}

// TestADeadNeighbourDoesNotPushTheSequenceUpForever.
//
// Two withdrawals, A and B. A signs the account's next sequence, 10, and the
// submit never reaches rippled. B signs 11 — correctly: A's 10 could still land
// — and rippled answers terPRE_SEQ, holds it, and drops it. A's window closes
// first, recovery frees it, and it signs again while B's 11 is still live.
//
// An allocator that takes "one past the highest live neighbour" signs A at 12,
// over B's 11, while the account still sits at 10. B's window closes, B takes
// 13 over A's 12, and so on: every cycle burns one attempt, the treasury's
// sequence never moves, and both end attempts_exhausted. The only sequence
// rippled will apply is the lowest one nobody live holds — 10 — and taking it
// is what lets B's 11 apply behind it.
func TestADeadNeighbourDoesNotPushTheSequenceUpForever(t *testing.T) {
	f := newFixture(t)
	a := f.withdrawalID
	b := f.seedWithdrawal(t)
	signer := &sequencingSigner{
		fakeSigner: fakeSigner{address: treasuryAddress},
		signed:     map[string]signedFields{},
	}
	node := &simulatedNode{
		t: t, f: f, signer: signer, sequence: 10, validated: 1000, fee: 12,
		dropNext: true,
	}
	worker, err := NewWorker(f.store, node, signer, WorkerConfig{
		Owner: "xrpl-worker", ProviderID: "rippled",
		NetworkIDs: []uuid.UUID{f.blockchainID}, LeaseDuration: 5 * time.Minute,
		LedgerWindow: 20, FeeDrops: 12,
	})
	if err != nil {
		t.Fatalf("build the worker: %v", err)
	}

	// One cycle is what the three scheduled loops do between two windows
	// closing: sign and send whatever is queued, settle what landed, then —
	// the scanner having read past the oldest open window — recover.
	const cycles = 8
	converged := false
	for cycle := 1; cycle <= cycles && !converged; cycle++ {
		f.signAndSendQueued(t, worker)
		f.drainSettlement(t)
		converged = f.statusOf(t, a) == "confirmed" && f.statusOf(t, b) == "confirmed"
		if !converged {
			f.closeOldestWindow(t, node)
			f.drainRecovery(t)
		}
	}
	if !converged {
		t.Fatalf("the lane did not converge in %d cycles: A is %s after %s attempts at "+
			"sequences %v, B is %s after %s attempts at %v; submits %v",
			cycles, f.statusOf(t, a), f.attemptsOf(t, a), f.sequences(t, a),
			f.statusOf(t, b), f.attemptsOf(t, b), f.sequences(t, b), node.submitted)
	}

	// One attempt each for the send that genuinely failed, one for the re-sign
	// that landed. Anything more was burned by the neighbour's mere existence.
	if got := f.attemptsOf(t, a); got != "2" {
		t.Fatalf("A spent %s attempts, want 2; submits %v", got, node.submitted)
	}
	if got := f.attemptsOf(t, b); got != "2" {
		t.Fatalf("B spent %s attempts, want 2; submits %v", got, node.submitted)
	}
	// A re-signed at the account's own 10, not past B; B re-signed at 11 behind
	// it. A retry at the same sequence is mutually exclusive with the original
	// on chain, which is what makes it free.
	if got := fmt.Sprint(f.sequences(t, a)); got != "[10 10]" {
		t.Fatalf("A signed sequences %s, want [10 10]", got)
	}
	if got := fmt.Sprint(f.sequences(t, b)); got != "[11 11]" {
		t.Fatalf("B signed sequences %s, want [11 11]", got)
	}
	var landed []string
	if err := f.db.Raw(`
		SELECT intent.withdrawal_id::text || '@' || intent.account_sequence::text
		  FROM xrpl_transaction_intents AS intent
		  JOIN signed_transaction_intents AS signed
		    ON signed.id = intent.signed_transaction_intent_id
		  JOIN chain_transactions AS chain
		    ON chain.blockchain_id = signed.blockchain_id
		   AND chain.tx_hash = signed.tx_hash
		 WHERE intent.blockchain_id = ?
		 ORDER BY intent.account_sequence
	`, f.blockchainID).Scan(&landed).Error; err != nil {
		t.Fatalf("read the landed intents: %v", err)
	}
	if want := []string{a.String() + "@10", b.String() + "@11"}; fmt.Sprint(landed) != fmt.Sprint(want) {
		t.Fatalf("landed intents %v, want exactly one per withdrawal at contiguous "+
			"sequences %v", landed, want)
	}
	if node.sequence != 12 {
		t.Fatalf("the account's next sequence is %d, want 12: both payments consumed "+
			"theirs", node.sequence)
	}
}
