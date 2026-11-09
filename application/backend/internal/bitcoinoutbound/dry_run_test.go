package bitcoinoutbound

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"fiatless/internal/bitcoinutxo"
	chainbitcoin "fiatless/internal/chainsync/bitcoin"
	"fiatless/internal/testutil"
	"fiatless/internal/treasurycustody"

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
}

func (n *dryRunNode) TestMempoolAccept(ctx context.Context, wire []byte) (string, error) {
	n.dryRuns = append(n.dryRuns, append([]byte(nil), wire...))
	if deadline, ok := ctx.Deadline(); ok {
		n.bound = time.Until(deadline)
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

// A refusal fails by name, coins free, asset unpayable; "not now" and no answer wait a block, spending no attempt.
func TestTheNodesDryRunDecidesEveryBitcoinPayoutBeforeItIsSigned(t *testing.T) {
	const refused = "failed/1/" + treasurycustody.NodeRefusesTransfer + "/" + treasurycustody.NodeRefusesTransfer + "/0/0/0"
	const waits = "queued/0/-/rpc_estimate_failed/0/0/0"
	for _, tc := range []struct {
		name, reason string
		err          error
		want         string
	}{
		{name: "it passes", want: "broadcast/1/-/-/2/1/1"},
		{name: "a node without the method", err: &chainbitcoin.RPCError{Code: -32601, Message: "Method not found"},
			want: "broadcast/1/-/-/2/1/1"},
		{name: "a method the node's whitelist withholds",
			err: errors.New("call testmempoolaccept: node returned HTTP 403 Forbidden"), want: "broadcast/1/-/-/2/1/1"},
		{name: "a parameter value the node will not take",
			err: &chainbitcoin.RPCError{Code: -8, Message: "Invalid parameter"}, want: "broadcast/1/-/-/2/1/1"},
		{name: "a parameter type the node will not take",
			err: &chainbitcoin.RPCError{Code: -3, Message: "Expected type bool, got number"}, want: "broadcast/1/-/-/2/1/1"},
		{name: "a dust output", reason: "dust", want: refused},
		{name: "a script it will not relay", reason: "scriptpubkey", want: refused},
		{name: "bytes it will not decode", err: &chainbitcoin.RPCError{Code: -22, Message: "TX decode failed"}, want: refused},
		{name: "bytes against the network's rules",
			err: &chainbitcoin.RPCError{Code: -26, Message: "bad-txns-in-belowout"}, want: refused},
		{name: "the node's own trouble", err: &chainbitcoin.RPCError{Code: -32603, Message: "Internal error"},
			want: waits},
		{name: "under the relay floor", reason: "min relay fee not met, 100 < 141", want: waits},
		{name: "under the mempool's floor", reason: "mempool min fee not met, 141 < 1000", want: waits},
		{name: "a full mempool", reason: "mempool full", want: waits},
		{name: "a replacement too cheap", reason: "insufficient fee, rejecting replacement", want: waits},
		{name: "a chain too long", reason: "too-long-mempool-chain, too many unconfirmed ancestors [limit: 25]",
			want: waits},
		{name: "a conflict in the mempool", reason: "txn-mempool-conflict", want: waits},
		{name: "a coin the node has not seen", reason: "missing-inputs", want: waits},
		// A lane node behind the scanner's still counts a coinbase coin young.
		{name: "a coinbase coin still maturing", reason: "bad-txns-premature-spend-of-coinbase, tried to spend coinbase at depth 99",
			want: waits},
		{name: "a node still starting", err: &chainbitcoin.RPCError{Code: -28, Message: "Loading block index…"},
			want: waits},
		{name: "no answer", err: errors.New("call testmempoolaccept: context deadline exceeded"), want: waits},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOutboundFixture(t)
			f.fund(t, "0x"+nonPalindromicTxID, 0, 900_000)
			node := &dryRunNode{reason: tc.reason, err: tc.err}

			var cycleErr error
			f.asRuntime(t, node, &stubFees{rate: 10}, func(worker *Worker) {
				cycleErr = worker.ProcessNext(context.Background())
			})

			if got := f.outcome(t); got != tc.want || len(node.dryRuns) != 1 || len(node.sends) != strings.Count(tc.want, "broadcast") {
				t.Fatalf("payout %s after %d dry run(s) and %d send(s) (the cycle answered %v), want %s",
					got, len(node.dryRuns), len(node.sends), cycleErr, tc.want)
			}
			if f.refused(t) != (tc.want == refused) {
				t.Fatalf("asset marked refused %v, want %v", f.refused(t), tc.want == refused)
			}
			// The merchant reads the failure message; the node's answer goes to the log.
			if message := f.scalar(t, `SELECT COALESCE(failure_message, '-') FROM withdrawals WHERE id = ?`,
				f.withdrawalID); tc.want == refused && message != treasurycustody.NodeRefusesTransferMessage {
				t.Fatalf("failure message %q, want the fixed one", message)
			}
			// About a block: the fee floor moves with blocks, and sooner the wait would crowd newer payouts.
			if tc.want == waits && f.scalar(t, `SELECT (next_attempt_at > clock_timestamp() + interval '5 minutes')::text
				 FROM withdrawals WHERE id = ?`, f.withdrawalID) != "true" {
				t.Fatal("a payout the node takes only later is due again before a block")
			}
		})
	}
}

// The scanner at next, at its node's head.
func (f *outboundFixture) scannerAt(t *testing.T, next int) {
	t.Helper()
	mustExec(t, f.db, `UPDATE chain_sync_checkpoints SET next_position = ?, observed_position = ? WHERE blockchain_id = ?`,
		next, next-1, f.blockchainID)
}

// A coin the node calls missing waits six blocks from its first such answer, however old; then it is gone.
func TestABitcoinCoinTheNodeStillCallsMissingSixBlocksAfterItFirstDidIsGone(t *testing.T) {
	const refused = "failed/1/" + treasurycustody.NodeRefusesTransfer + "/" + treasurycustody.NodeRefusesTransfer + "/0/0/0"
	const waits = "queued/0/-/rpc_estimate_failed/0/0/0"
	for blocks, want := range map[int]string{5: waits, 6: refused} {
		t.Run(fmt.Sprintf("%d blocks after", blocks), func(t *testing.T) {
			f := newOutboundFixture(t)
			f.fund(t, "0x"+nonPalindromicTxID, 0, 900_000)
			// The coin confirmed at 5, seven blocks before the node first calls it missing.
			f.scannerAt(t, 12)
			node := &dryRunNode{reason: "missing-inputs"}
			var cycleErr error
			f.asRuntime(t, node, &stubFees{rate: 10}, func(worker *Worker) {
				// The deferral reports the answer; the row is what must say it waits.
				_ = worker.ProcessNext(context.Background())
				if got := f.outcome(t); got != waits {
					t.Fatalf("at the first answer the payout is %s, want %s", got, waits)
				}
				f.scannerAt(t, 12+blocks)
				f.due(t)
				cycleErr = worker.ProcessNext(context.Background())
			})
			if got := f.outcome(t); got != want || len(node.dryRuns) != 2 || len(node.sends) != 0 {
				t.Fatalf("payout %s after %d dry run(s) and %d send(s) (the cycle answered %v), want %s",
					got, len(node.dryRuns), len(node.sends), cycleErr, want)
			}
		})
	}
}

// A missing answer twice the wait old is an earlier episode, so the wait starts again rather than calling it gone.
func TestAnOldMissingAnswerStartsTheWaitAgain(t *testing.T) {
	const refused = "failed/1/" + treasurycustody.NodeRefusesTransfer + "/" + treasurycustody.NodeRefusesTransfer + "/0/0/0"
	const waits = "queued/0/-/rpc_estimate_failed/0/0/0"
	for age, want := range map[int]string{11: refused, 12: waits} {
		t.Run(fmt.Sprintf("%d blocks old", age), func(t *testing.T) {
			f := newOutboundFixture(t)
			coin := f.fund(t, "0x"+nonPalindromicTxID, 0, 900_000)
			mustExec(t, f.db, `UPDATE bitcoin_utxos SET node_missing_since_position = 12 WHERE id = ?`, coin)
			f.scannerAt(t, 12+age)
			f.asRuntime(t, &dryRunNode{reason: "missing-inputs"}, &stubFees{rate: 10}, func(worker *Worker) {
				_ = worker.ProcessNext(context.Background())
			})
			if got := f.outcome(t); got != want {
				t.Fatalf("payout %s, want %s", got, want)
			}
		})
	}
}

// A treasury coin spent outside, mined but not ingested: every payout that selects it waits for the UTXO ingester,
// however long the scanner has held the spend, and the ingested spend lets them pay from another coin.
func TestACoinSpentOutsideMakesPayoutsWaitForTheIngester(t *testing.T) {
	f := newOutboundFixture(t)
	spent := "0x" + nonPalindromicTxID
	f.fund(t, spent, 0, 900_000) // the largest, so every payout selects it first
	f.fund(t, "0x"+strings.Repeat("7c", 32), 0, 800_000)
	second := f.seedWithdrawal(t, "0.005")
	f.scannerAt(t, 12)
	node := &dryRunNode{reason: "missing-inputs"}
	both := func() string {
		return f.scalar(t, `
			SELECT string_agg(status || '/' || attempt_count || '/' || COALESCE(failure_code, '-'), ', '
			                  ORDER BY created_at, id)
			  FROM withdrawals WHERE id IN (?, ?)`, f.withdrawalID, second)
	}
	f.asRuntime(t, node, &stubFees{rate: 10}, func(worker *Worker) {
		for cycle := 0; cycle < 2; cycle++ {
			_ = worker.ProcessNext(context.Background())
		}
		if got := both(); got != "queued/0/-, queued/0/-" || f.refused(t) {
			t.Fatalf("before the scanner holds the spend: %s (asset refused %v), want both waiting", got, f.refused(t))
		}
		// The scanner holds the spend and is eight blocks past the first answer; the ingester has not run.
		f.recordSpend(t, "0x"+strings.Repeat("9e", 32), []string{spent + ":0"})
		f.scannerAt(t, 20)
		mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp() WHERE id IN (?, ?)`,
			f.withdrawalID, second)
		for cycle := 0; cycle < 2; cycle++ {
			_ = worker.ProcessNext(context.Background())
		}
		if got := both(); got != "queued/0/-, queued/0/-" || f.refused(t) {
			t.Fatalf("while the spend waits for the ingester: %s (asset refused %v), want both waiting", got,
				f.refused(t))
		}
		f.ingest(t)
		node.reason = ""
		mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp() WHERE id IN (?, ?)`,
			f.withdrawalID, second)
		_ = worker.ProcessNext(context.Background())
	})
	// The other coin pays the first; its change is not spendable yet, so the second waits for the treasury.
	if got := both(); got != "broadcast/1/-, queued/0/-" || len(node.sends) != 1 {
		t.Fatalf("once the spend is ingested: %s after %d send(s), want broadcast/1/-, queued/0/- after one",
			got, len(node.sends))
	}
}

// The node checks the bytes the lane records and sends, and only briefly: signing holds the ledger rows meanwhile.
func TestTheBitcoinDryRunIsTheVersionTheLaneRecordsAndSends(t *testing.T) {
	f := newOutboundFixture(t)
	f.fund(t, "0x"+nonPalindromicTxID, 0, 900_000)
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

// A dearer version the node will not take, now or at all, is never recorded: the version it was given goes out again.
func TestADearerBitcoinVersionTheNodeRefusesLeavesTheOneItHas(t *testing.T) {
	for name, reason := range map[string]string{
		"not now": "insufficient fee, rejecting replacement",
		"at all":  "non-mandatory-script-verify-flag (Invalid Schnorr signature)",
	} {
		t.Run(name, func(t *testing.T) {
			f := newOutboundFixture(t)
			f.fund(t, "0x"+nonPalindromicTxID, 0, 900_000)
			node := &dryRunNode{sendErr: errors.New("post to node: context deadline exceeded")}
			f.resendCycles(t, node, 10, 1)

			node.reason, node.sendErr = reason, nil
			if failures := f.resendCycles(t, node, 11, 1); len(failures) != 0 {
				t.Fatalf("the cycle failed: %v", failures)
			}
			if got := f.payoutState(t); got != "broadcast 2/10 send_outcome_unknown intents=1 holds=2 coin=reserved cases=0" {
				t.Fatalf("payout = %s, want the first version sent again and taken", got)
			}
			if len(node.dryRuns) != 2 || len(node.sends) != 2 || !bytes.Equal(node.sends[1], node.sends[0]) {
				t.Fatalf("%d dry run(s), %d send(s), the second the first again: %v; want 2, 2, true",
					len(node.dryRuns), len(node.sends), len(node.sends) == 2 && bytes.Equal(node.sends[1], node.sends[0]))
			}
			if f.refused(t) {
				t.Fatal("a refused replacement marked the asset unpayable; the payout it replaces still pays")
			}
		})
	}
}

// Home's "Ready to pay out" reads 0 for the coin while the node refuses its payouts, even with no custody reading taken.
func TestABitcoinAssetTheNodeRefusedIsPayableAgainOnceAPayoutOfItPasses(t *testing.T) {
	f := newOutboundFixture(t)
	f.fund(t, "0x"+nonPalindromicTxID, 0, 900_000)
	f.fund(t, "0x"+nonPalindromicTxID, 1, 600_000)
	f.fund(t, "0x"+nonPalindromicTxID, 2, 600_000)
	metaID := uuid.New()
	mustExec(t, f.db, `INSERT INTO wallet_meta (id, main_wallet, blockchain_id) VALUES (?, ?, ?)`,
		metaID, f.treasury, f.blockchainID)
	mustExec(t, f.db, `
		INSERT INTO wallets (id, address, meta_id, "index", derivation_path, created_at, updated_at)
		VALUES (?, ?, ?, 0, 'm/86h/1h/0h/0/0', now(), now())`, uuid.New(), f.treasury, metaID)
	fees, err := NewPolicyFeeSource(staticEstimator(0.0001), bitcoinutxo.FeeRatePolicy{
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
	// The three coins less a three-input fee at the 10 sat/vB ceiling.
	if got := payable(); got != "0.0209771" {
		t.Fatalf("premise: payable %s, want 0.0209771", got)
	}
	if got := f.scalar(t, `SELECT count(*)::text FROM treasury_custody`); got != "0" {
		t.Fatalf("premise: %s custody reading(s), want none", got)
	}

	node := &dryRunNode{reason: "dust"}
	f.asRuntime(t, node, fees, func(worker *Worker) { f.cycles(t, worker, 1) })
	if got := f.outcome(t); !strings.HasPrefix(got, "failed/1/"+treasurycustody.NodeRefusesTransfer) {
		t.Fatalf("the refused payout is %s, want failed by name", got)
	}
	if got := payable(); got != "0" {
		t.Fatalf("payable %s after the node refused a payout, want 0", got)
	}
	// A second refusal finds the asset marked already, and that is no error.
	f.withdrawalID = f.seedWithdrawal(t, "0.005")
	f.asRuntime(t, node, fees, func(worker *Worker) { f.cycles(t, worker, 1) })
	if got := f.outcome(t); !strings.HasPrefix(got, "failed/1/"+treasurycustody.NodeRefusesTransfer) {
		t.Fatalf("the second refused payout is %s, want failed by name", got)
	}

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
	// The larger coins went to the payouts; the last less a one-input fee.
	if got := payable(); got != "0.0059887" {
		t.Fatalf("payable %s once a payout passed, want 0.0059887", got)
	}
}

// One version, at maxfeerate 0 as for the send; the node's reason is its own, and only an answer is one.
func TestTheBitcoinDryRunAsksTheNodesMempoolOfTheSignedBytes(t *testing.T) {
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
