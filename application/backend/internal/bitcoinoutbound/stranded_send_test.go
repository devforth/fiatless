package bitcoinoutbound

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

// Answers as told, and before its first answer lets the slow original record the refusal it heard.
type lateRefusalNode struct {
	f        *outboundFixture
	t        *testing.T
	original PreparedTransaction
	// The attempt this node's send went out under, and what the original's late record returned.
	sentUnder   uuid.UUID
	originalErr error
	sends       int
}

func (n *lateRefusalNode) SendRaw(_ context.Context, _ []byte) (SendOutcome, string, error) {
	n.sends++
	if n.sends == 1 {
		n.sentUnder = uuid.MustParse(n.f.scalar(n.t, `
			SELECT id::text FROM outbound_broadcast_attempts WHERE withdrawal_id = ? AND status = 'started'`,
			n.f.withdrawalID))
		_, n.originalErr = n.f.store.Broadcast(context.Background(), n.original, 0,
			func(context.Context, []byte) (SendOutcome, string, error) {
				return SendRejected, "", errors.New("-26: insufficient priority")
			})
	}
	return SendAccepted, "", nil
}

func (n *lateRefusalNode) TestMempoolAccept(context.Context, []byte) (string, error) { return "", nil }

// W10-C1 on the payout lane: a send that outlived its claim is closed unknown before anything goes out again, so a
// slow original's refusal can never be recorded over bytes a node took.
func TestAStrandedPayoutSendIsClosedBeforeItGoesOutAgain(t *testing.T) {
	f := newOutboundFixture(t)
	f.fund(t, "0x"+nonPalindromicTxID, 0, 900_000)
	dying, err := f.store.Claim(context.Background(), "worker-that-dies", []uuid.UUID{f.blockchainID},
		1500*time.Millisecond)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	original, err := f.store.PrepareSignedTransaction(context.Background(), dying.Lease, f.signer, f.request())
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	f.awaitLapsedLease(t)

	node := &lateRefusalNode{f: f, t: t, original: original}
	f.asRuntime(t, node, &stubFees{rate: 10}, func(worker *Worker) { f.cycles(t, worker, 1) })

	if got := f.scalar(t, `SELECT status FROM outbound_broadcast_attempts WHERE id = ?`, node.sentUnder); got != "accepted" {
		t.Fatalf("the send a node took is recorded %s", got)
	}
	if node.sends != 1 || node.sentUnder == original.BroadcastAttemptID {
		t.Fatalf("the replica sent %d times under the stranded attempt %t; want once, under an attempt of its own",
			node.sends, node.sentUnder == original.BroadcastAttemptID)
	}
	if got := f.scalar(t, `SELECT status || '/' || safe_error_code FROM outbound_broadcast_attempts WHERE id = ?`,
		original.BroadcastAttemptID); got != "ambiguous/"+codeSendOutcomeUnknown {
		t.Fatalf("the stranded attempt is %s, want ambiguous/%s", got, codeSendOutcomeUnknown)
	}
	if !errors.Is(node.originalErr, ErrStateConflict) {
		t.Fatalf("the slow original's late record = %v, want a conflict", node.originalErr)
	}
	if got := f.payoutState(t); got != "broadcast 2/10 signing_lease_expired intents=1 holds=2 coin=reserved cases=0" {
		t.Fatalf("payout = %s", got)
	}
}

// The slow original's late answer is another replica's to record: its worker logs it and the cycle succeeds.
func TestALateAnswerToAClosedPayoutSendFailsNoCycle(t *testing.T) {
	f := newOutboundFixture(t)
	f.fund(t, "0x"+nonPalindromicTxID, 0, 900_000)
	dying, err := f.store.Claim(context.Background(), "worker-that-dies", []uuid.UUID{f.blockchainID},
		1500*time.Millisecond)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	prepared, err := f.store.PrepareSignedTransaction(context.Background(), dying.Lease, f.signer, f.request())
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	f.awaitLapsedLease(t)
	if closed, err := f.store.CloseStrandedSends(context.Background(), []uuid.UUID{f.blockchainID}); err != nil ||
		closed != 1 {
		t.Fatalf("close = %d, %v; want the one stranded send", closed, err)
	}
	worker := f.worker(t, &stubNode{outcome: SendRejected, err: errors.New("-26: insufficient priority")},
		&stubFees{rate: 10})
	if err := worker.send(context.Background(), dying.Lease, prepared); err != nil {
		t.Fatalf("a late answer to a closed send failed the cycle: %v", err)
	}
	if got := f.scalar(t, `SELECT status FROM outbound_broadcast_attempts WHERE id = ?`,
		prepared.BroadcastAttemptID); got != "ambiguous" {
		t.Fatalf("the late answer overwrote the closed attempt: %s", got)
	}
}
