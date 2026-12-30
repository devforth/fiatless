package bitcoinoutbound

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/bitcoinutxo"
	chainbitcoin "github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"

	"github.com/btcsuite/btcd/wire/v2"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Answers testmempoolaccept as told and accepts every send; records the bytes of both, and how long a dry run may wait.
type dryRunNode struct {
	reason  string
	err     error
	sendErr error
	dryRuns [][]byte
	sends   [][]byte
	bound   time.Duration
	// Another connection, which at each dry run reads whether the bytes, their coins and their holds had committed.
	reader *gorm.DB
	unheld int
	// What another worker does while the node runs the bytes.
	meanwhile func()
}

func (n *dryRunNode) TestMempoolAccept(ctx context.Context, wire []byte) (string, error) {
	n.dryRuns = append(n.dryRuns, append([]byte(nil), wire...))
	if deadline, ok := ctx.Deadline(); ok {
		n.bound = time.Until(deadline)
	}
	if n.reader != nil {
		var held bool
		if err := n.reader.Raw(`
			SELECT EXISTS (
			    SELECT 1 FROM signed_transaction_intents AS signed
			      JOIN bitcoin_transaction_intents AS version ON version.signed_transaction_intent_id = signed.id
			      JOIN bitcoin_utxo_reservations AS coins ON coins.id = version.reservation_id AND coins.status = 'active'
			     WHERE signed.signed_transaction_bytes = ?
			       AND (SELECT count(*) FROM withdrawal_reservations AS hold
			             WHERE hold.withdrawal_id = signed.withdrawal_id AND hold.status = 'active') = 2)`,
			wire).Row().Scan(&held); err != nil || !held {
			n.unheld++
		}
	}
	if n.meanwhile != nil {
		n.meanwhile()
	}
	return n.reason, n.err
}

func (n *dryRunNode) SendRaw(_ context.Context, wire []byte) (SendOutcome, string, error) {
	n.sends = append(n.sends, append([]byte(nil), wire...))
	if n.sendErr != nil {
		return SendAmbiguous, "", n.sendErr
	}
	return SendAccepted, "", nil
}

// No custody reading is taken: the mark must not need one.
func (f *outboundFixture) refused(t *testing.T) bool {
	t.Helper()
	return f.scalar(t, `SELECT EXISTS (SELECT 1 FROM treasury_transfer_refusals
		 WHERE blockchain_id = ? AND chain_asset_id = ?)::text`, f.blockchainID, f.assetID) == "true"
}

// What a payout waits as once the node answers its committed bytes: refused, or not yet, at its floor or for itself.
const (
	dryRunRefused = "queued/1/-/" + codeNodeRejected + "/2/1/1"
	dryRunFloor   = "queued/0/-/" + codeFeeBelowNodeFloor + "/2/1/1"
	dryRunLater   = "queued/0/-/" + sweepNodeNotReady + "/2/1/1"
)

// The dry run handed the signed bytes to the node inside the signing transaction, and a refusal or
// a "not now" rolled back their coins, so a later version over other coins could land beside them. The bytes, their
// coins and holds now commit first: a refusal spends the attempt, a "not now" waits about a block refunded, and both
// keep the coins.
func TestTheNodesDryRunDecidesEveryBitcoinSendOfCommittedBytes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, reason string
		err          error
		want         string
	}{
		{name: "it passes", want: "broadcast/1/-/-/2/1/1"},
		{name: "a node without the method", err: &chainbitcoin.RPCError{Code: -32601, Message: "Method not found"},
			want: "broadcast/1/-/-/2/1/1"},
		{name: "a method the node's whitelist withholds",
			err: errors.New("call testmempoolaccept: node returned HTTP 403"), want: "broadcast/1/-/-/2/1/1"},
		{name: "a parameter value the node will not take",
			err: &chainbitcoin.RPCError{Code: -8, Message: "Invalid parameter"}, want: "broadcast/1/-/-/2/1/1"},
		{name: "a parameter type the node will not take",
			err: &chainbitcoin.RPCError{Code: -3, Message: "Expected type bool, got number"}, want: "broadcast/1/-/-/2/1/1"},
		{name: "bytes it holds already", reason: "txn-already-in-mempool", want: "broadcast/1/-/-/2/1/1"},
		{name: "bytes it holds under another witness", reason: "txn-same-nonwitness-data-in-mempool", want: "broadcast/1/-/-/2/1/1"},
		{name: "bytes its chain holds", reason: "txn-already-known", want: "broadcast/1/-/-/2/1/1"},
		{name: "a dust output", reason: "dust", want: dryRunRefused},
		{name: "a script it will not relay", reason: "scriptpubkey", want: dryRunRefused},
		{name: "bytes it will not decode", err: &chainbitcoin.RPCError{Code: -22, Message: "TX decode failed"},
			want: dryRunRefused},
		{name: "bytes against the network's rules",
			err: &chainbitcoin.RPCError{Code: -26, Message: "bad-txns-in-belowout"}, want: dryRunRefused},
		{name: "the node's own trouble", err: &chainbitcoin.RPCError{Code: -32603, Message: "Internal error"},
			want: dryRunLater},
		{name: "under the relay floor", reason: "min relay fee not met, 100 < 141", want: dryRunFloor},
		{name: "under the mempool's floor", reason: "mempool min fee not met, 141 < 1000", want: dryRunFloor},
		{name: "a full mempool", reason: "mempool full", want: dryRunFloor},
		{name: "a replacement too cheap", reason: "insufficient fee, rejecting replacement", want: dryRunFloor},
		{name: "a chain too long", reason: "too-long-mempool-chain, too many unconfirmed ancestors [limit: 25]",
			want: dryRunLater},
		{name: "a conflict in the mempool", reason: "txn-mempool-conflict", want: dryRunLater},
		{name: "a coin the node has not seen", reason: "missing-inputs", want: dryRunLater},
		// A lane node behind the scanner's still counts a coinbase coin young.
		{name: "a coinbase coin still maturing", reason: "bad-txns-premature-spend-of-coinbase, tried to spend coinbase at depth 99",
			want: dryRunLater},
		{name: "a node still starting", err: &chainbitcoin.RPCError{Code: -28, Message: "Loading block index…"},
			want: dryRunLater},
		{name: "no answer", err: errors.New("call testmempoolaccept: context deadline exceeded"), want: dryRunLater},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOutboundFixture(t)
			f.fund(t, nonPalindromicTxID, 0, 900_000)
			node := &dryRunNode{reason: tc.reason, err: tc.err, reader: f.db}

			var cycleErr error
			f.asRuntime(t, node, &stubFees{rate: 10}, func(worker *Worker) {
				cycleErr = worker.ProcessNext(context.Background())
			})

			if node.unheld != 0 {
				t.Fatalf("the node was shown signed bytes %d time(s) before their coins and holds committed", node.unheld)
			}
			if got := f.outcome(t); got != tc.want || len(node.dryRuns) != 1 || len(node.sends) != strings.Count(tc.want, "broadcast") {
				t.Fatalf("payout %s after %d dry run(s) and %d send(s) (the cycle answered %v), want %s",
					got, len(node.dryRuns), len(node.sends), cycleErr, tc.want)
			}
			if f.refused(t) != (tc.want == dryRunRefused) {
				t.Fatalf("asset marked refused %v, want %v", f.refused(t), tc.want == dryRunRefused)
			}
			// About a block: the fee floor moves with blocks, and sooner the wait would crowd newer payouts.
			if waits := tc.want == dryRunFloor || tc.want == dryRunLater; waits && f.scalar(t, `
				SELECT (next_attempt_at > clock_timestamp() + interval '5 minutes')::text
				  FROM withdrawals WHERE id = ?`, f.withdrawalID) != "true" {
				t.Fatal("a payout the node takes only later is due again before a block")
			}
		})
	}
}

// A passing dry run lifts a refusal recorded before it, never one another worker recorded while it ran.
func TestAPassingBitcoinDryRunLiftsOnlyARefusalRecordedBeforeIt(t *testing.T) {
	t.Parallel()
	for _, during := range []bool{false, true} {
		t.Run(fmt.Sprintf("recorded during it %t", during), func(t *testing.T) {
			f := newOutboundFixture(t)
			f.fund(t, nonPalindromicTxID, 0, 900_000)
			refuse := func() {
				if err := treasurycustody.RecordTransferRefusal(context.Background(), f.db, f.blockchainID,
					f.assetID); err != nil {
					t.Error(err)
				}
			}
			refuse()
			node := &dryRunNode{}
			if during {
				node.meanwhile = refuse
			}
			f.asRuntime(t, node, &stubFees{rate: 10}, func(worker *Worker) { f.cycles(t, worker, 1) })
			if got := f.outcome(t); got != "broadcast/1/-/-/2/1/1" || len(node.dryRuns) != 1 {
				t.Fatalf("premise: payout %s after %d dry run(s), want sent after one", got, len(node.dryRuns))
			}
			if f.refused(t) != during {
				t.Fatalf("asset marked refused %t after a passing dry run, want %t", f.refused(t), during)
			}
		})
	}
}

// The bytes' own txid, as the network names it.
func shownTxID(t *testing.T, raw []byte) string {
	t.Helper()
	var shown wire.MsgTx
	if err := shown.Deserialize(bytes.NewReader(raw)); err != nil {
		t.Fatalf("the node was shown no transaction: %v", err)
	}
	return shown.TxHash().String()
}

// The node, or a provider in front of it, sends on the bytes it was shown: they land, and the payout settles on them,
// once, with no version ever signed over the treasury's other coin.
func TestBytesTheNodeWasShownLandAsTheirPayoutsOnlyPayment(t *testing.T) {
	t.Parallel()
	for _, reason := range []string{"min relay fee not met, 100 < 141", "dust"} {
		t.Run(reason, func(t *testing.T) {
			f := newOutboundFixture(t)
			f.fund(t, nonPalindromicTxID, 0, 900_000)
			f.fund(t, strings.Repeat("7c", 32), 0, 800_000)
			node := &dryRunNode{reason: reason}
			f.asRuntime(t, node, &stubFees{rate: 10}, func(worker *Worker) { f.cycles(t, worker, 1) })
			reservation := uuid.MustParse(f.scalar(t, `SELECT id::text FROM bitcoin_utxo_reservations
				 WHERE withdrawal_id = ? AND status = 'active'`, f.withdrawalID))
			if len(node.dryRuns) != 1 || len(node.sends) != 0 {
				t.Fatalf("premise: %d dry run(s), %d send(s); want the bytes shown once and never sent", len(node.dryRuns),
					len(node.sends))
			}
			shown := shownTxID(t, node.dryRuns[0])
			f.observeSpend(t, shown, f.spentOutpoints(t, reservation))

			node.reason = ""
			f.due(t)
			f.asRuntime(t, node, &stubFees{rate: 12}, func(worker *Worker) {
				f.cycles(t, worker, 1)
				if err := worker.SettleNext(context.Background()); err != nil {
					t.Fatalf("settle: %v", err)
				}
			})
			if got := f.scalar(t, `
				SELECT w.status || '/' || w.tx_hash ||
				       '/versions=' || (SELECT count(*) FROM bitcoin_transaction_intents WHERE withdrawal_id = w.id) ||
				       '/settled=' || (SELECT count(*) FROM ledger_postings
				                        WHERE withdrawal_id = w.id AND source_type = 'withdrawal_settlement') ||
				       '/held=' || (SELECT count(*) FROM withdrawal_reservations
				                     WHERE withdrawal_id = w.id AND status = 'active') ||
				       '/coins=' || (SELECT string_agg(status, ',' ORDER BY status) FROM bitcoin_utxos
				                      WHERE blockchain_id = w.blockchain_id)
				  FROM withdrawals AS w WHERE w.id = ?`, f.withdrawalID); got !=
				"confirmed/"+shown+"/versions=1/settled=2/held=0/coins=available,spent" {
				t.Fatalf("after the shown bytes landed the payout is %s, want it confirmed on them once", got)
			}
			if len(node.sends) != 0 {
				t.Fatalf("the lane sent %d version(s) after the shown bytes landed", len(node.sends))
			}
		})
	}
}

// E1, the operator's exit from a payout the node refuses for good: a self-spend of one of its coins confirms, so its
// bytes can never land, and the operator ends it as not paid, which gives back its other coin.
func TestAPayoutTheNodeRefusesEndsOnceASelfSpendOfOneOfItsCoinsConfirms(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.fund(t, nonPalindromicTxID, 0, 300_000)
	f.fund(t, strings.Repeat("7c", 32), 0, 300_000)
	node := &dryRunNode{reason: "dust"}
	f.asRuntime(t, node, &stubFees{rate: 10}, func(worker *Worker) { f.cycles(t, worker, 1) })
	reservation := uuid.MustParse(f.scalar(t, `SELECT id::text FROM bitcoin_utxo_reservations
		 WHERE withdrawal_id = ? AND status = 'active'`, f.withdrawalID))
	if got := f.outcome(t); got != dryRunRefused {
		t.Fatalf("premise: the refused payout is %s, want %s", got, dryRunRefused)
	}
	f.observeSpend(t, foreignSpend, f.spentOutpoints(t, reservation)[:1])
	f.asRuntime(t, node, &stubFees{rate: 10}, func(worker *Worker) { f.cycles(t, worker, 1) })
	if got := f.scalar(t, `SELECT attention_reason_code FROM outbound_reconciliation_cases WHERE withdrawal_id = ?`,
		f.withdrawalID); got != codeSignedCoinsSpentElsewhere {
		t.Fatalf("parked as %s, want %s", got, codeSignedCoinsSpentElsewhere)
	}
	failed, err := f.failSpent(t)
	if err != nil || failed.ReleasedHolds != 2 {
		t.Fatalf("the door = %+v, %v; want both holds back", failed, err)
	}
	if got := f.scalar(t, `
		SELECT w.status || '/' || w.failure_code || '/' ||
		       (SELECT string_agg(status, ',' ORDER BY status) FROM bitcoin_utxos WHERE blockchain_id = w.blockchain_id)
		  FROM withdrawals AS w WHERE w.id = ?`, f.withdrawalID); got != "failed/failed_by_operator/available,spent" {
		t.Fatalf("after the exit the payout and coins are %s, want failed with the other coin available", got)
	}
}

// A refusal the node keeps giving spends one attempt a claim, each over the same bytes, and the last parks the payout for
// an operator with its coins and holds: its bytes may still be mined, so nothing gives them back.
func TestABitcoinPayoutTheNodeKeepsRefusingIsParkedWithItsCoins(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.fund(t, nonPalindromicTxID, 0, 900_000)
	node := &dryRunNode{reason: "dust"}
	if failures := f.resendCycles(t, node, 10, 12); len(failures) != 0 {
		t.Fatalf("the cycles failed: %v", failures)
	}
	if got, want := f.payoutState(t),
		"queued 10/10 "+codeSignedAttemptsExhausted+" intents=1 holds=2 coin=reserved cases=1"; got != want {
		t.Fatalf("after its attempts the refused payout is %s, want %s", got, want)
	}
	same := 0
	for _, shown := range node.dryRuns {
		if bytes.Equal(shown, node.dryRuns[0]) {
			same++
		}
	}
	if len(node.dryRuns) != 10 || same != 10 || len(node.sends) != 0 {
		t.Fatalf("the node was shown %d version(s), %d of them the first, and sent %d; want the one version ten times "+
			"and no send", len(node.dryRuns), same, len(node.sends))
	}
}

// A coin the node calls missing waits six blocks from its first such answer, however old; then it is refused.
func TestABitcoinCoinTheNodeStillCallsMissingSixBlocksAfterItFirstDidIsRefused(t *testing.T) {
	t.Parallel()
	for blocks, want := range map[int64]string{5: dryRunLater, 6: dryRunRefused} {
		t.Run(fmt.Sprintf("%d blocks after", blocks), func(t *testing.T) {
			f := newOutboundFixture(t)
			f.fund(t, nonPalindromicTxID, 0, 900_000)
			// The coin confirmed at 5, seven blocks before the node first calls it missing.
			f.scannerAt(t, 12)
			node := &dryRunNode{reason: "missing-inputs"}
			f.asRuntime(t, node, &stubFees{rate: 10}, func(worker *Worker) {
				f.cycles(t, worker, 1)
				if got := f.outcome(t); got != dryRunLater {
					t.Fatalf("at the first answer the payout is %s, want %s", got, dryRunLater)
				}
				f.scannerAt(t, 12+blocks)
				f.due(t)
				f.cycles(t, worker, 1)
			})
			if got := f.outcome(t); got != want || len(node.dryRuns) != 2 || len(node.sends) != 0 {
				t.Fatalf("payout %s after %d dry run(s) and %d send(s), want %s", got, len(node.dryRuns),
					len(node.sends), want)
			}
		})
	}
}

// A head the node lied about starts no wait, which would end only when the scanner passed it: the next answer does.
func TestAMissingAnswerUnderALyingHeadStartsNoWait(t *testing.T) {
	t.Parallel()
	for name, head := range map[string]int64{"far ahead": 1 << 40, "the largest": math.MaxInt64} {
		t.Run(name, func(t *testing.T) {
			f := newOutboundFixture(t)
			f.fund(t, nonPalindromicTxID, 0, 900_000)
			f.scannerAt(t, 12)
			mustExec(t, f.db, `UPDATE chain_sync_checkpoints SET observed_position = ?`, head)
			f.asRuntime(t, &dryRunNode{reason: "missing-inputs"}, &stubFees{rate: 10}, func(worker *Worker) {
				f.cycles(t, worker, 1)
				for _, at := range []struct {
					next int64
					want string
				}{{13, dryRunLater}, {19, dryRunRefused}} {
					f.scannerAt(t, at.next)
					f.due(t)
					f.cycles(t, worker, 1)
					if got := f.outcome(t); got != at.want {
						t.Fatalf("with the scanner at %d the payout is %s, want %s", at.next, got, at.want)
					}
				}
			})
		})
	}
}

// A missing answer twice the wait old is an earlier episode, so the wait starts again rather than calling it gone.
func TestAnOldMissingAnswerStartsTheWaitAgain(t *testing.T) {
	t.Parallel()
	for age, want := range map[int64]string{11: dryRunRefused, 12: dryRunLater} {
		t.Run(fmt.Sprintf("%d blocks old", age), func(t *testing.T) {
			f := newOutboundFixture(t)
			f.fund(t, nonPalindromicTxID, 0, 900_000)
			f.scannerAt(t, 12)
			f.asRuntime(t, &dryRunNode{reason: "missing-inputs"}, &stubFees{rate: 10}, func(worker *Worker) {
				f.cycles(t, worker, 1)
				f.scannerAt(t, 12+age)
				f.due(t)
				f.cycles(t, worker, 1)
			})
			if got := f.outcome(t); got != want {
				t.Fatalf("payout %s, want %s", got, want)
			}
		})
	}
}

// Calls missing only the coins of spent; takes everything else.
type spentCoinNode struct {
	spent string
	sends int
}

func (n *spentCoinNode) TestMempoolAccept(_ context.Context, raw []byte) (string, error) {
	var tx wire.MsgTx
	if err := tx.Deserialize(bytes.NewReader(raw)); err != nil {
		return "", err
	}
	for _, input := range tx.TxIn {
		if input.PreviousOutPoint.Hash.String() == n.spent {
			return "missing-inputs", nil
		}
	}
	return "", nil
}

func (n *spentCoinNode) SendRaw(context.Context, []byte) (SendOutcome, string, error) {
	n.sends++
	return SendAccepted, "", nil
}

// A treasury coin spent outside, mined but not ingested: the payout holding it waits for the UTXO ingester, however
// long the scanner has held the spend, the next pays from another coin, and the ingested spend parks the first for the
// spent-coins door, never to be signed over other coins.
func TestACoinSpentOutsideMakesItsPayoutWaitForTheIngester(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	spent := nonPalindromicTxID
	f.fund(t, spent, 0, 900_000) // the largest, so the first payout selects it
	f.fund(t, strings.Repeat("7c", 32), 0, 800_000)
	second := f.seedWithdrawal(t, "0.005")
	f.scannerAt(t, 12)
	node := &spentCoinNode{spent: spent}
	both := func() string {
		return f.scalar(t, `
			SELECT string_agg(w.status || '/' || w.attempt_count || '/' || COALESCE(w.last_error, '-') || '/' ||
			                  (SELECT count(*) FROM bitcoin_transaction_intents WHERE withdrawal_id = w.id), ', '
			                  ORDER BY w.created_at, w.id)
			  FROM withdrawals AS w WHERE w.id IN (?, ?)`, f.withdrawalID, second)
	}
	f.asRuntime(t, node, &stubFees{rate: 10}, func(worker *Worker) {
		f.cycles(t, worker, 2)
		if got, want := both(), "queued/0/"+sweepNodeNotReady+"/1, broadcast/1/-/1"; got != want {
			t.Fatalf("before the scanner holds the spend: %s, want %s", got, want)
		}
		// The scanner holds the spend and is eight blocks past the first answer; the ingester has not run.
		f.recordSpend(t, foreignSpend, []string{spent + ":0"})
		f.scannerAt(t, 20)
		f.due(t)
		f.cycles(t, worker, 1)
		if got, want := both(), "queued/0/"+sweepNodeNotReady+"/1, broadcast/1/-/1"; got != want || f.refused(t) {
			t.Fatalf("while the spend waits for the ingester: %s (asset refused %v), want %s", got, f.refused(t), want)
		}
		f.ingest(t)
		f.cycles(t, worker, 1)
	})
	if got, want := both(), "queued/0/"+codeSignedCoinsSpentElsewhere+"/1, broadcast/1/-/1"; got != want ||
		node.sends != 1 {
		t.Fatalf("once the spend is ingested: %s after %d send(s), want %s after one", got, node.sends, want)
	}
}

// The node checks the bytes the lane records and sends, and only briefly.
func TestTheBitcoinDryRunIsTheVersionTheLaneRecordsAndSends(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.fund(t, nonPalindromicTxID, 0, 900_000)
	node := &dryRunNode{}
	f.asRuntime(t, node, &stubFees{rate: 10}, func(worker *Worker) { f.cycles(t, worker, 1) })

	var recorded []byte
	if err := f.db.Raw(`SELECT signed_transaction_bytes FROM signed_transaction_intents WHERE withdrawal_id = ?`,
		f.withdrawalID).Row().Scan(&recorded); err != nil {
		t.Fatalf("read the recorded version: %v", err)
	}
	if len(node.dryRuns) != 1 || len(node.sends) != 1 ||
		!bytes.Equal(node.dryRuns[0], recorded) || !bytes.Equal(node.sends[0], recorded) {
		t.Fatalf("the node checked %d version(s) and was sent %d; want the recorded bytes, once each",
			len(node.dryRuns), len(node.sends))
	}
	if node.bound <= 0 || node.bound > 20*time.Second {
		t.Fatalf("the dry run may wait %s, want at most 20s", node.bound)
	}
}

// A dearer version commits over the same coins before the node sees it; one the node will not take, now or at all,
// waits as a refused send does, and the version the node took before lands as the payout's one payment.
func TestADearerBitcoinVersionTheNodeRefusesWaitsOverTheSameCoins(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ reason, want string }{
		"not now": {"insufficient fee, rejecting replacement",
			"queued 1/10 " + codeFeeBelowNodeFloor + " intents=2 holds=2 coin=reserved cases=0"},
		"at all": {"non-mandatory-script-verify-flag (Invalid Schnorr signature)",
			"queued 2/10 " + codeNodeRejected + " intents=2 holds=2 coin=reserved cases=0"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newOutboundFixture(t)
			f.fund(t, nonPalindromicTxID, 0, 900_000)
			node := &dryRunNode{sendErr: errors.New("post to node: context deadline exceeded")}
			f.resendCycles(t, node, 10, 1)

			node.reason, node.sendErr = tc.reason, nil
			if failures := f.resendCycles(t, node, 11, 1); len(failures) != 0 {
				t.Fatalf("the cycle failed: %v", failures)
			}
			if got := f.payoutState(t); got != tc.want {
				t.Fatalf("payout = %s, want %s", got, tc.want)
			}
			if len(node.dryRuns) != 2 || len(node.sends) != 1 || bytes.Equal(node.dryRuns[1], node.sends[0]) {
				t.Fatalf("%d dry run(s), %d send(s); want both versions shown and only the first sent",
					len(node.dryRuns), len(node.sends))
			}
			// The first version, which the node may hold, lands.
			f.observeSpend(t, shownTxID(t, node.sends[0]), []string{nonPalindromicTxID + ":0"})
			node.reason = ""
			f.asRuntime(t, node, &stubFees{rate: 11}, func(worker *Worker) {
				f.cycles(t, worker, 1)
				if err := worker.SettleNext(context.Background()); err != nil {
					t.Fatalf("settle: %v", err)
				}
			})
			if got := f.scalar(t, `SELECT status || '/' || tx_hash FROM withdrawals WHERE id = ?`, f.withdrawalID); got !=
				"confirmed/"+shownTxID(t, node.sends[0]) {
				t.Fatalf("the payout is %s, want confirmed on the first version", got)
			}
		})
	}
}

// Home's "Ready to pay out" reads 0 for the coin while the node refuses its payouts, even with no custody reading taken.
func TestABitcoinAssetTheNodeRefusedIsPayableAgainOnceAPayoutOfItPasses(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	for vout, sats := range []int64{900_000, 800_000, 700_000, 650_000, 600_000} {
		f.fund(t, nonPalindromicTxID, vout, sats)
	}
	metaID := uuid.New()
	testutil.SeedCustodyRoot(t, f.db, metaID, f.blockchainID, f.treasury)
	mustExec(t, f.db, `
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path, created_at, updated_at)
		VALUES (?, ?, ?, 0, 'm/86h/1h/0h/0/0', now(), now())`, uuid.New(), f.treasury, metaID)
	fees, err := NewPolicyFeeSource(staticEstimator(10_000), bitcoinutxo.FeeRatePolicy{
		ConfirmationTarget: 6, MinimumSatPerVByte: 1, MaximumSatPerVByte: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	ceilings := f.worker(t, &dryRunNode{}, fees).PayoutCeilings()
	payable := func() string {
		value := "not listed"
		testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			networks, err := treasurycustody.Overview(context.Background(), runtime, ceilings)
			if err != nil {
				t.Fatalf("overview: %v", err)
			}
			for _, network := range networks {
				for _, asset := range network.Assets {
					if asset.AssetID == f.assetID {
						value = asset.Payable
					}
				}
			}
		})
		return value
	}
	if got := payable(); got == "0" || got == "not listed" {
		t.Fatalf("premise: payable %s, want the five coins less their fee", got)
	}
	if got := f.scalar(t, `SELECT count(*)::text FROM treasury_custody`); got != "0" {
		t.Fatalf("premise: %s custody reading(s), want none", got)
	}
	// A refused payout tries again after its delay; these wait an hour, so each cycle claims the newest.
	setBack := func() {
		mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp() + interval '1 hour'
			 WHERE id = ? AND status = 'queued'`, f.withdrawalID)
	}

	node := &dryRunNode{reason: "dust"}
	f.asRuntime(t, node, fees, func(worker *Worker) { f.cycles(t, worker, 1) })
	if got := f.outcome(t); got != dryRunRefused {
		t.Fatalf("the refused payout is %s, want %s", got, dryRunRefused)
	}
	if got := payable(); got != "0" {
		t.Fatalf("payable %s after the node refused a payout, want 0", got)
	}
	setBack()
	// A second refusal finds the asset marked already, and that is no error.
	f.withdrawalID = f.seedWithdrawal(t, "0.005")
	f.asRuntime(t, node, fees, func(worker *Worker) { f.cycles(t, worker, 1) })
	if got := f.outcome(t); got != dryRunRefused {
		t.Fatalf("the second refused payout is %s, want %s", got, dryRunRefused)
	}
	setBack()

	// A node that will not run the dry run sends the next payout unchecked, which proves nothing about the refusal.
	node.reason, node.err = "", &chainbitcoin.RPCError{Code: -32601, Message: "Method not found"}
	f.withdrawalID = f.seedWithdrawal(t, "0.005")
	f.asRuntime(t, node, fees, func(worker *Worker) { f.cycles(t, worker, 1) })
	if got := f.outcome(t); got != "broadcast/1/-/-/2/1/1" {
		t.Fatalf("the payout past a node that will not run the dry run is %s, want sent", got)
	}
	if got := payable(); got != "0" {
		t.Fatalf("payable %s after an unchecked payout, want 0 until one passes", got)
	}

	node.err = nil
	f.withdrawalID = f.seedWithdrawal(t, "0.005")
	f.asRuntime(t, node, fees, func(worker *Worker) { f.cycles(t, worker, 1) })
	if got := f.outcome(t); got != "broadcast/1/-/-/2/1/1" {
		t.Fatalf("the next payout is %s, want sent", got)
	}
	// The refused payouts hold their coins still; the last coin less a one-input fee.
	if got := payable(); got != "0.0059887" {
		t.Fatalf("payable %s once a payout passed, want 0.0059887", got)
	}
}

// One version, at maxfeerate 0 as for the send; the node's reason is its own, and only an answer is one.
func TestTheBitcoinDryRunAsksTheNodesMempoolOfTheSignedBytes(t *testing.T) {
	t.Parallel()
	wire := []byte{0x02, 0x00, 0xab}
	for _, tc := range []struct {
		name, reply string
		status      int
		reason      string
		unanswered  string
	}{
		{name: "it would take them", status: 200,
			reply: `{"result":[{"txid":"aa","wtxid":"bb","allowed":true,"vsize":141,"fees":{"base":0.0000141}}],"error":null,"id":1}`},
		{name: "it refuses them", status: 200,
			reply:  `{"result":[{"txid":"aa","wtxid":"bb","allowed":false,"reject-reason":"dust","reject-details":"dust"}],"error":null,"id":1}`,
			reason: "dust"},
		// Stored on the payout's attempt and logged, as an error's message is.
		{name: "it refuses them with a page", status: 200,
			reply: `{"result":[{"txid":"aa","allowed":false,"reject-reason":"see /v1/SECRETKEY ` +
				strings.Repeat("x", 1<<20) + `"}],"error":null,"id":1}`,
			reason: "see … " + strings.Repeat("x", 512-len("see /v1/SECRETKEY ")) + "… (truncated)"},
		{name: "it refuses them without a reason", status: 200,
			reply: `{"result":[{"txid":"aa","allowed":false}],"error":null,"id":1}`, reason: "refused without a reason"},
		{name: "it will not read them", status: 500,
			reply: `{"result":null,"error":{"code":-22,"message":"TX decode failed"},"id":1}`, unanswered: "-22"},
		{name: "no result", status: 200, reply: `{"result":[],"error":null,"id":1}`, unanswered: "unreadable"},
		// What the lane reads as a method Core's rpcwhitelist withholds.
		{name: "a method the node's whitelist withholds", status: 403, unanswered: "node returned HTTP 403"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var asked struct {
				Method string            `json:"method"`
				Params []json.RawMessage `json:"params"`
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				_ = json.Unmarshal(body, &asked)
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.reply)
			}))
			t.Cleanup(server.Close)
			client, err := chainbitcoin.NewNodeClient(chainbitcoin.NodeConfig{Endpoint: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			node, err := NewNodeRPC(client)
			if err != nil {
				t.Fatal(err)
			}

			reason, err := node.TestMempoolAccept(context.Background(), wire)

			if asked.Method != "testmempoolaccept" || len(asked.Params) != 2 ||
				string(asked.Params[0]) != `["`+hex.EncodeToString(wire)+`"]` || string(asked.Params[1]) != "0" {
				t.Fatalf("asked %s %s, want testmempoolaccept of the one hex version at maxfeerate 0",
					asked.Method, asked.Params)
			}
			if tc.unanswered != "" {
				if err == nil || !strings.Contains(err.Error(), tc.unanswered) {
					t.Fatalf("TestMempoolAccept = %q, %v; want an error naming %q", reason, err, tc.unanswered)
				}
				return
			}
			if err != nil || reason != tc.reason {
				t.Fatalf("TestMempoolAccept = %q, %v; want %q", reason, err, tc.reason)
			}
		})
	}
}
