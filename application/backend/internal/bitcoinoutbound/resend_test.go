package bitcoinoutbound

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	chainbitcoin "github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Records every wire it is handed and answers as told.
type wireNode struct {
	outcome SendOutcome
	err     error
	wires   [][]byte
}

func (n *wireNode) SendRaw(_ context.Context, wire []byte) (SendOutcome, string, error) {
	n.wires = append(n.wires, append([]byte(nil), wire...))
	return n.outcome, "", n.err
}

func (n *wireNode) TestMempoolAccept(context.Context, []byte) (string, error) { return "", nil }

// status attempts/max last_error, then intents, active holds, the coin and open cases.
func (f *outboundFixture) payoutState(t *testing.T) string {
	t.Helper()
	return f.scalar(t, `
		SELECT w.status || ' ' || w.attempt_count || '/' || w.max_attempts || ' ' || COALESCE(w.last_error, '-') ||
		       ' intents=' || (SELECT count(*) FROM signed_transaction_intents WHERE withdrawal_id = w.id) ||
		       ' holds=' || (SELECT count(*) FROM withdrawal_reservations
		                      WHERE withdrawal_id = w.id AND status = 'active') ||
		       ' coin=' || (SELECT string_agg(status, ',') FROM bitcoin_utxos WHERE blockchain_id = w.blockchain_id) ||
		       ' cases=' || (SELECT count(*) FROM outbound_reconciliation_cases
		                      WHERE withdrawal_id = w.id AND status NOT IN ('resolved', 'cancelled'))
		  FROM withdrawals AS w WHERE w.id = ?`, f.withdrawalID)
}

// The lane's retry delay has passed.
func (f *outboundFixture) retryDue(t *testing.T) {
	t.Helper()
	mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp()
		 WHERE id = ? AND status = 'queued'`, f.withdrawalID)
}

// Runs cycles of the lane as the runtime role, each once the retry is due; returns the cycles' errors.
func (f *outboundFixture) resendCycles(t *testing.T, node Node, rate int64, cycles int) []error {
	t.Helper()
	var failures []error
	f.asRuntime(t, node, &stubFees{rate: rate}, func(worker *Worker) {
		for range cycles {
			f.retryDue(t)
			if err := worker.ProcessNext(context.Background()); err != nil {
				failures = append(failures, err)
			}
		}
	})
	return failures
}

func (n *wireNode) sentAgain(first []byte) int {
	again := 0
	for _, wire := range n.wires[1:] {
		if bytes.Equal(wire, first) {
			again++
		}
	}
	return again
}

// Signing is deterministic, so the same rate signs the same bytes: they must go out again, not fail on the index.
func TestAnUnansweredBitcoinSendGoesOutAgain(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name          string
		rate          int64
		want          string
		sentSameBytes int
	}{
		{"at an unchanged rate the signed bytes", 10, "broadcast 2/10 send_outcome_unknown intents=1 holds=2 coin=reserved cases=0", 1},
		{"at a higher rate a dearer version", 11, "broadcast 2/10 send_outcome_unknown intents=2 holds=2 coin=reserved cases=0", 0},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			f := newOutboundFixture(t)
			f.fund(t, nonPalindromicTxID, 0, 900_000)
			node := &wireNode{outcome: SendAmbiguous, err: errors.New("post to node: context deadline exceeded")}
			f.resendCycles(t, node, 10, 1)

			node.outcome, node.err = SendAccepted, nil
			if failures := f.resendCycles(t, node, testCase.rate, 3); len(failures) != 0 {
				t.Fatalf("cycles failed: %v", failures)
			}
			if got := f.payoutState(t); got != testCase.want {
				t.Fatalf("payout = %s, want %s", got, testCase.want)
			}
			if len(node.wires) != 2 || node.sentAgain(node.wires[0]) != testCase.sentSameBytes {
				t.Fatalf("the node got %d wires, %d of them the first one again; want 2 and %d",
					len(node.wires), node.sentAgain(node.wires[0]), testCase.sentSameBytes)
			}
		})
	}
}

// Back-pressure: a node that does not answer a re-send costs the payout nothing, however long it lasts.
func TestAnUnansweredResendSpendsNoAttempt(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.fund(t, nonPalindromicTxID, 0, 900_000)
	node := &wireNode{outcome: SendAmbiguous, err: errors.New("connection reset by peer")}
	f.resendCycles(t, node, 10, 15)
	if got := f.payoutState(t); got != "queued 1/10 send_outcome_unknown intents=1 holds=2 coin=reserved cases=0" {
		t.Fatalf("after fifteen unanswered sends the payout is %s, want the first attempt only", got)
	}
	if len(node.wires) != 15 || node.sentAgain(node.wires[0]) != 14 {
		t.Fatalf("the node got %d wires, %d the first again; want 15 and 14", len(node.wires), node.sentAgain(node.wires[0]))
	}
	node.outcome, node.err = SendAccepted, nil
	f.resendCycles(t, node, 10, 1)
	if got := f.payoutState(t); got != "broadcast 2/10 send_outcome_unknown intents=1 holds=2 coin=reserved cases=0" {
		t.Fatalf("once the node answered the payout is %s", got)
	}
}

// A refusal over the node's fee floor or its start is back-pressure, not an answer about the payout's bytes: neither
// the first send nor any re-send spends an attempt.
func TestAResendTheNodeRefusesOverItsOwnStateSpendsNoAttempt(t *testing.T) {
	t.Parallel()
	for _, refusal := range []struct {
		err  error
		code string
	}{
		{errors.New("-26: mempool min fee not met"), codeFeeBelowNodeFloor},
		{errors.New("-26: min relay fee not met, 200 < 226"), codeFeeBelowNodeFloor},
		{errors.New("-26: insufficient fee, rejecting replacement"), codeFeeBelowNodeFloor},
		{&chainbitcoin.RPCError{Code: -28, Message: "Loading block index…"}, sweepNodeNotReady},
	} {
		t.Run(refusal.err.Error(), func(t *testing.T) {
			f := newOutboundFixture(t)
			f.fund(t, nonPalindromicTxID, 0, 900_000)
			node := &wireNode{outcome: SendRejected, err: refusal.err}
			f.resendCycles(t, node, 10, 12)
			if got, want := f.payoutState(t),
				"queued 0/10 "+refusal.code+" intents=1 holds=2 coin=reserved cases=0"; got != want {
				t.Fatalf("after twelve refusals the payout is %s, want %s", got, want)
			}
			// About a block, so a payout stuck on its fee never crowds out the payouts behind it.
			if got := f.scalar(t, `SELECT (next_attempt_at > clock_timestamp() + interval '5 minutes')::text
				  FROM withdrawals WHERE id = ?`, f.withdrawalID); got != "true" {
				t.Fatal("a refunded re-send is due again before a block could move the fee floor")
			}
			node.outcome, node.err = SendAccepted, nil
			f.resendCycles(t, node, 10, 1)
			if got, want := f.payoutState(t),
				"broadcast 1/10 "+refusal.code+" intents=1 holds=2 coin=reserved cases=0"; got != want {
				t.Fatalf("once the node took it the payout is %s, want %s", got, want)
			}
			if len(node.wires) != 13 || node.sentAgain(node.wires[0]) != 12 {
				t.Fatalf("the node got %d wires, %d the first again; want 13 and 12",
					len(node.wires), node.sentAgain(node.wires[0]))
			}
		})
	}
}

// The estimate rises every cycle and the node's floor stays above it: each claim signs a dearer version the node
// refuses, none spends an attempt, and the version the node finally takes goes out.
func TestARisingEstimateUnderTheNodesFloorSpendsNoAttempt(t *testing.T) {
	t.Parallel()
	for _, refusal := range []struct {
		err  error
		code string
	}{
		{errors.New("-26: mempool min fee not met, 1000 < 20000"), codeFeeBelowNodeFloor},
		{&chainbitcoin.RPCError{Code: -28, Message: "Loading block index…"}, sweepNodeNotReady},
	} {
		t.Run(refusal.code, func(t *testing.T) {
			f := newOutboundFixture(t)
			f.fund(t, nonPalindromicTxID, 0, 900_000)
			node := &wireNode{outcome: SendRejected, err: refusal.err}
			for rate := int64(10); rate < 22; rate++ {
				if failures := f.resendCycles(t, node, rate, 1); len(failures) != 0 {
					t.Fatalf("the cycle at %d sat/vB failed: %v", rate, failures)
				}
			}
			if got, want := f.payoutState(t),
				"queued 0/10 "+refusal.code+" intents=12 holds=2 coin=reserved cases=0"; got != want {
				t.Fatalf("after twelve dearer versions the node refused the payout is %s, want %s", got, want)
			}
			if got := f.scalar(t, `SELECT (next_attempt_at > clock_timestamp() + interval '5 minutes')::text
				  FROM withdrawals WHERE id = ?`, f.withdrawalID); got != "true" {
				t.Fatal("a refused version is signed again before a block could move the fee floor")
			}
			node.outcome, node.err = SendAccepted, nil
			f.resendCycles(t, node, 22, 1)
			if got, want := f.payoutState(t),
				"broadcast 1/10 "+refusal.code+" intents=13 holds=2 coin=reserved cases=0"; got != want {
				t.Fatalf("once the node took the next version the payout is %s, want %s", got, want)
			}
			versions := map[string]bool{}
			for _, wire := range node.wires {
				versions[string(wire)] = true
			}
			if len(node.wires) != 13 || len(versions) != 13 {
				t.Fatalf("the node got %d wires of %d versions, want 13 of 13", len(node.wires), len(versions))
			}
		})
	}
}

// The stored bytes are what a re-send trusts, so bytes that no longer match their digest never leave.
func TestAResendOfBytesThatNoLongerMatchTheirDigestIsRefused(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.fund(t, nonPalindromicTxID, 0, 900_000)
	node := &wireNode{outcome: SendAmbiguous, err: errors.New("connection reset by peer")}
	f.resendCycles(t, node, 10, 1)
	// Intents are immutable; this throwaway database may corrupt one.
	mustExec(t, f.db, `ALTER TABLE signed_transaction_intents DISABLE TRIGGER signed_transaction_intents_immutable`)
	mustExec(t, f.db, `
		UPDATE signed_transaction_intents SET signed_transaction_bytes = signed_transaction_bytes || '\x00'::bytea
		 WHERE withdrawal_id = ?`, f.withdrawalID)
	failures := f.resendCycles(t, node, 10, 1)
	if len(failures) != 1 || !strings.Contains(failures[0].Error(), "does not match its recorded digest") {
		t.Fatalf("a re-send of altered bytes = %v, want the digest refusal", failures)
	}
	if len(node.wires) != 1 {
		t.Fatalf("altered bytes reached the node: %d sends", len(node.wires))
	}
}

// A payout of the whole coin leaves no change: past the rate it was signed at, its coins pay no dearer fee.
func TestAFeeRiseTheHeldCoinsCannotPayResendsTheSignedBytes(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	// 113 vB at 10 sat/vB is 1130 sat; the 1200 left over pays 10 but not 11.
	f.fund(t, nonPalindromicTxID, 0, 501_200)
	node := &wireNode{outcome: SendRejected, err: errors.New("-26: mempool min fee not met, 1130 < 1695")}
	f.resendCycles(t, node, 10, 1)
	node.outcome, node.err = SendAccepted, nil
	if failures := f.resendCycles(t, node, 12, 2); len(failures) != 0 {
		t.Fatalf("cycles failed: %v", failures)
	}
	if got := f.payoutState(t); got != "broadcast 1/10 fee_below_node_floor intents=1 holds=2 coin=reserved cases=0" {
		t.Fatalf("payout = %s, want its signed bytes sent again", got)
	}
	if len(node.wires) != 2 || node.sentAgain(node.wires[0]) != 1 {
		t.Fatalf("the node got %d wires, %d the first again; want 2 and 1", len(node.wires), node.sentAgain(node.wires[0]))
	}
}

// The fee already held still pays the signed bytes when the ledger's balance cannot hold a dearer one.
func TestAFeeRiseTheLedgerCannotHoldResendsTheSignedBytes(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.fund(t, nonPalindromicTxID, 0, 900_000)
	node := &wireNode{outcome: SendAmbiguous, err: errors.New("connection reset by peer")}
	f.resendCycles(t, node, 10, 1)
	// 0.00502 left: the 0.005 and its 1560 sat fee at 10 sat/vB, but not 3120 sat at 20.
	f.adjust(t, "debit", "0.99498")
	node.outcome, node.err = SendAccepted, nil
	if failures := f.resendCycles(t, node, 20, 1); len(failures) != 0 {
		t.Fatalf("the cycle at 20 sat/vB failed: %v", failures)
	}
	if got := f.payoutState(t); got != "broadcast 2/10 send_outcome_unknown intents=1 holds=2 coin=reserved cases=0" {
		t.Fatalf("payout = %s, want its signed bytes sent again", got)
	}
	if len(node.wires) != 2 || node.sentAgain(node.wires[0]) != 1 {
		t.Fatalf("the node got %d wires, %d the first again; want 2 and 1", len(node.wires), node.sentAgain(node.wires[0]))
	}
}

// A higher rate that the leftover pays in full, with no change either way, signs the very bytes already stored.
func TestAHigherRateThatSignsTheSameBytesSendsTheStoredOnes(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	// 1500 left over: no change at 10 or 11 sat/vB, so both versions would pay 1500.
	f.fund(t, nonPalindromicTxID, 0, 501_500)
	node := &wireNode{outcome: SendAmbiguous, err: errors.New("connection reset by peer")}
	f.resendCycles(t, node, 10, 1)
	node.outcome, node.err = SendAccepted, nil
	if failures := f.resendCycles(t, node, 11, 1); len(failures) != 0 {
		t.Fatalf("the cycle at 11 sat/vB failed: %v", failures)
	}
	if got := f.payoutState(t); got != "broadcast 2/10 send_outcome_unknown intents=1 holds=2 coin=reserved cases=0" {
		t.Fatalf("payout = %s, want its stored bytes sent again", got)
	}
	if len(node.wires) != 2 || node.sentAgain(node.wires[0]) != 1 {
		t.Fatalf("the node got %d wires, %d the first again; want 2 and 1", len(node.wires), node.sentAgain(node.wires[0]))
	}
}

// A cheaper version cannot replace a dearer one in any mempool, so a lower estimate sends the dearest again.
func TestABitcoinPayoutIsSignedAgainOnlyAboveEveryRate(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.fund(t, nonPalindromicTxID, 0, 900_000)
	node := &wireNode{outcome: SendAmbiguous, err: errors.New("connection reset by peer")}
	f.resendCycles(t, node, 20, 1)
	f.resendCycles(t, node, 25, 1)
	if len(node.wires) != 2 || bytes.Equal(node.wires[0], node.wires[1]) {
		t.Fatalf("premise: two versions, got %d wires", len(node.wires))
	}
	dearest := node.wires[1]
	f.resendCycles(t, node, 15, 1)
	f.resendCycles(t, node, 25, 1)
	if got := f.payoutState(t); got != "queued 2/10 send_outcome_unknown intents=2 holds=2 coin=reserved cases=0" {
		t.Fatalf("payout = %s, want no version below or at the dearest rate", got)
	}
	if len(node.wires) != 4 || !bytes.Equal(node.wires[2], dearest) || !bytes.Equal(node.wires[3], dearest) {
		t.Fatalf("the node got %d wires; the estimate at 15 and 25 must send the 25 sat/vB version again", len(node.wires))
	}
}

// Whatever else the node refuses is an answer about the bytes: it spends the attempt, and the budget parks the payout.
func TestAResendTheNodeRefusesSpendsItsAttempt(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.fund(t, nonPalindromicTxID, 0, 900_000)
	node := &wireNode{outcome: SendRejected, err: errors.New("-26: non-mandatory-script-verify-flag")}
	f.resendCycles(t, node, 10, 12)
	if got := f.payoutState(t); got != "queued 10/10 "+codeSignedAttemptsExhausted+" intents=1 holds=2 coin=reserved cases=1" {
		t.Fatalf("payout = %s, want the budget spent and the payout parked", got)
	}
	if len(node.wires) != 10 || node.sentAgain(node.wires[0]) != 9 {
		t.Fatalf("the node got %d wires, %d the first again; want 10 and 9", len(node.wires), node.sentAgain(node.wires[0]))
	}
}

// A re-send cut short by a crash is a stranded send like any other: recovery sends the same bytes.
func TestARecoveredResendSendsTheSameBytes(t *testing.T) {
	f := newOutboundFixture(t)
	f.fund(t, nonPalindromicTxID, 0, 900_000)
	first := f.signAndLoseTheAnswer(t)
	f.retryDue(t)
	// Short enough to lapse for real, long enough to open the send under.
	dying, err := f.store.Claim(context.Background(), "worker-that-dies", []uuid.UUID{f.blockchainID}, 1500*time.Millisecond)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	resend, err := f.store.PrepareResend(context.Background(), dying.Lease, "bitcoin-core")
	if err != nil {
		t.Fatalf("open the re-send: %v", err)
	}
	if resend.SignedTransactionIntentID != first.SignedTransactionIntentID {
		t.Fatal("the re-send opened another version")
	}
	f.awaitLapsedLease(t)
	node := &wireNode{outcome: SendAmbiguous, err: errors.New("connection reset by peer")}
	f.resendCycles(t, node, 10, 1)
	if len(node.wires) != 1 || !bytes.Equal(node.wires[0], first.Wire()) {
		t.Fatalf("recovery sent %d wires, want the signed bytes once", len(node.wires))
	}
	if got := f.payoutState(t); got != "queued 1/10 send_outcome_unknown intents=1 holds=2 coin=reserved cases=0" {
		t.Fatalf("payout = %s, want the recovered re-send refunded like any other", got)
	}
}

// The lane's refund, as the role the lane runs as. A nil code clears last_error, as ck_withdrawals_error requires.
func (f *outboundFixture) requeueWithRefund(t *testing.T, fence int64, code any) (err error) {
	t.Helper()
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		err = runtime.Exec(`
			UPDATE withdrawals
			   SET status = 'queued', next_attempt_at = clock_timestamp(), attempt_count = attempt_count - 1,
			       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
			       last_error = ?::text, last_error_at = CASE WHEN ?::text IS NULL THEN NULL ELSE clock_timestamp() END,
			       updated_at = clock_timestamp()
			 WHERE id = ? AND lease_fencing_token = ?`, code, code, f.withdrawalID, fence).Error
	})
	return err
}

// Requeues the claim as a spent attempt.
func (f *outboundFixture) requeueSpent(t *testing.T) {
	t.Helper()
	mustExec(t, f.db, `
		UPDATE withdrawals SET status = 'queued', next_attempt_at = clock_timestamp(),
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL, updated_at = clock_timestamp()
		 WHERE id = ?`, f.withdrawalID)
}

// Signs a version dearer than every one before it under the claim, and records the node's answer to its send.
func (f *outboundFixture) signAnswered(t *testing.T, claim *Execution, rate int64, status, code string) {
	t.Helper()
	request := f.request()
	request.FeeRateSatPerVByte = rate
	signed, err := f.store.PrepareSignedTransaction(context.Background(), claim.Lease, f.signer, request)
	if err != nil {
		t.Fatalf("sign at %d sat/vB: %v", rate, err)
	}
	f.recordAttempt(t, signed.BroadcastAttemptID, status, code)
}

// Opens a re-send of the dearest version under the claim, and records the node's answer to it; "" leaves it open.
func (f *outboundFixture) resendAnswered(t *testing.T, claim *Execution, status, code string) uuid.UUID {
	t.Helper()
	resend, err := f.store.PrepareResend(context.Background(), claim.Lease, "bitcoin-core")
	if err != nil {
		t.Fatalf("open the re-send: %v", err)
	}
	if status != "" {
		f.recordAttempt(t, resend.BroadcastAttemptID, status, code)
	}
	return resend.BroadcastAttemptID
}

func (f *outboundFixture) recordAttempt(t *testing.T, attemptID uuid.UUID, status, code string) {
	t.Helper()
	mustExec(t, f.db, `
		UPDATE outbound_broadcast_attempts
		   SET status = ?, safe_error_code = ?, completed_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE id = ?`, status, code, attemptID)
}

// The schema refunds a claim only for the back-pressure its own send recorded: the node's floor or start, whichever
// Bitcoin version the send carried, or no answer to bytes an earlier claim signed.
func TestTheSchemaRefundsOnlyTheBackPressureAClaimsOwnSendRecorded(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.fund(t, nonPalindromicTxID, 0, 900_000)
	const refused = "withdrawal attempt count may change only on a fenced signing claim or a no-send refund"

	unanswered := f.claim(t)
	f.signAnswered(t, unanswered, 10, "ambiguous", codeSendOutcomeUnknown)
	testutil.RequireRefusal(t, f.requeueWithRefund(t, unanswered.Lease.FencingToken, codeSendOutcomeUnknown),
		"23514", refused, "refund a claim whose own version went unanswered")
	testutil.RequireRefusal(t, f.requeueWithRefund(t, unanswered.Lease.FencingToken, codeFeeBelowNodeFloor),
		"23514", refused, "refund a claim under an answer its send did not record")
	f.requeueSpent(t)

	bytesRefused := f.claim(t)
	f.signAnswered(t, bytesRefused, 20, "rejected", codeNodeRejected)
	testutil.RequireRefusal(t, f.requeueWithRefund(t, bytesRefused.Lease.FencingToken, codeNodeRejected),
		"23514", refused, "refund a claim whose own version the node refused")
	f.requeueSpent(t)

	floored := f.claim(t)
	f.signAnswered(t, floored, 30, "rejected", codeFeeBelowNodeFloor)
	if err := f.requeueWithRefund(t, floored.Lease.FencingToken, codeFeeBelowNodeFloor); err != nil {
		t.Fatalf("refund a claim whose own version the node refused on its floor: %v", err)
	}
	f.retryDue(t)
	starting := f.claim(t)
	f.resendAnswered(t, starting, "rejected", sweepNodeNotReady)
	if err := f.requeueWithRefund(t, starting.Lease.FencingToken, sweepNodeNotReady); err != nil {
		t.Fatalf("refund a re-send the node refused while it started: %v", err)
	}

	f.retryDue(t)
	resending := f.claim(t)
	resend := f.resendAnswered(t, resending, "", "")
	testutil.RequireRefusal(t, f.requeueWithRefund(t, resending.Lease.FencingToken, codeSendOutcomeUnknown),
		"23514", refused, "refund a re-send with no recorded answer")
	f.recordAttempt(t, resend, "ambiguous", codeSendOutcomeUnknown)
	testutil.RequireRefusal(t, f.requeueWithRefund(t, resending.Lease.FencingToken, codeFeeBelowNodeFloor),
		"23514", refused, "refund a re-send under another answer")
	testutil.RequireRefusal(t, f.requeueWithRefund(t, resending.Lease.FencingToken, nil),
		"23514", refused, "refund a re-send with no code")
	if err := f.requeueWithRefund(t, resending.Lease.FencingToken, codeSendOutcomeUnknown); err != nil {
		t.Fatalf("refund the re-send the node did not answer: %v", err)
	}

	f.retryDue(t)
	refusing := f.claim(t)
	f.resendAnswered(t, refusing, "rejected", codeNodeRejected)
	testutil.RequireRefusal(t, f.requeueWithRefund(t, refusing.Lease.FencingToken, codeNodeRejected),
		"23514", refused, "refund a re-send the node refused")

	// Only Bitcoin keys a version by its claim's fence, so another family's refused send spends its attempt.
	// A payout of its own: a Tron one is not signed beside a send that may land.
	f = newOutboundFixture(t)
	f.fund(t, nonPalindromicTxID, 0, 900_000)
	foreign := f.claim(t)
	intentID, attemptID := uuid.New(), uuid.New()
	mustExec(t, f.db, `
		INSERT INTO signed_transaction_intents (
			id, withdrawal_id, blockchain_id, chain_asset_id, signing_generation, withdrawal_fencing_token,
			protocol, protocol_identity, tx_hash, signed_transaction_bytes, signed_transaction_sha256,
			signer_key_reference, signed_by, signed_at, tron_expiration
		) VALUES (?, ?, ?, ?, 99, ?, 'tron', '{}'::jsonb, repeat('7a', 32), '\x01'::bytea,
			sha256('\x01'::bytea), 'fixture', ?, clock_timestamp(), clock_timestamp())`,
		intentID, f.withdrawalID, f.blockchainID, f.assetID, foreign.Lease.FencingToken, foreign.Lease.Owner)
	mustExec(t, f.db, `
		INSERT INTO outbound_broadcast_attempts (
			id, attempt_token, signed_transaction_intent_id, withdrawal_id, blockchain_id,
			withdrawal_fencing_token, attempt_number, provider, status, safe_context, worker_id, started_at
		) VALUES (?, ?, ?, ?, ?, ?, 1, 'fixture', 'started', '{}'::jsonb, ?, clock_timestamp())`,
		attemptID, uuid.New(), intentID, f.withdrawalID, f.blockchainID,
		foreign.Lease.FencingToken, foreign.Lease.Owner)
	f.recordAttempt(t, attemptID, "rejected", codeFeeBelowNodeFloor)
	testutil.RequireRefusal(t, f.requeueWithRefund(t, foreign.Lease.FencingToken, codeFeeBelowNodeFloor),
		"23514", refused, "refund another family's send refused on the node's floor")
}

// Only Bitcoin's versions spend one set of coins; any other intent is sent under the claim that signed it.
func TestOnlyABitcoinIntentIsSentUnderALaterClaim(t *testing.T) {
	f := newOutboundFixture(t)
	f.fund(t, nonPalindromicTxID, 0, 900_000)
	first := f.claim(t)
	foreignIntent := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO signed_transaction_intents (
			id, withdrawal_id, blockchain_id, chain_asset_id, signing_generation, withdrawal_fencing_token,
			protocol, protocol_identity, tx_hash, signed_transaction_bytes, signed_transaction_sha256,
			signer_key_reference, signed_by, signed_at, tron_expiration
		) VALUES (?, ?, ?, ?, 99, ?, 'tron', '{}'::jsonb, repeat('7a', 32), '\x01'::bytea,
			sha256('\x01'::bytea), 'fixture', ?, clock_timestamp(), clock_timestamp())`,
		foreignIntent, f.withdrawalID, f.blockchainID, f.assetID, first.Lease.FencingToken, first.Lease.Owner)
	mustExec(t, f.db, `
		UPDATE withdrawals SET status = 'queued', next_attempt_at = clock_timestamp(),
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL, updated_at = clock_timestamp()
		 WHERE id = ?`, f.withdrawalID)
	later := f.claim(t)
	err := f.db.Exec(`
		INSERT INTO outbound_broadcast_attempts (
			id, attempt_token, signed_transaction_intent_id, withdrawal_id, blockchain_id,
			withdrawal_fencing_token, attempt_number, provider, status, safe_context, worker_id, started_at
		) VALUES (?, ?, ?, ?, ?, ?, 1, 'fixture', 'started', '{}'::jsonb, ?, clock_timestamp())`,
		uuid.New(), uuid.New(), foreignIntent, f.withdrawalID, f.blockchainID,
		later.Lease.FencingToken, later.Lease.Owner).Error
	testutil.RequireRefusal(t, err, "40001", "broadcast attempt fencing token must match its immutable signed intent",
		"send another family's intent under a later claim")
}
