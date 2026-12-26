package xrploutbound

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// rippled's JSON-RPC over HTTP: every account holds 50 XRP and owns one object.
type fakeRippled struct {
	mu      sync.Mutex
	submits int
	// simulate's engine result; empty answers unknownCmd, as a node before rippled 2.4 does, and "error:<code>" that error.
	simulateResult string
	simulated      []map[string]any
	// What another worker does while the node runs it.
	meanwhile func()
}

func (r *fakeRippled) serve(w http.ResponseWriter, req *http.Request) {
	var call struct {
		Method string           `json:"method"`
		Params []map[string]any `json:"params"`
	}
	_ = json.NewDecoder(req.Body).Decode(&call)
	params := map[string]any{}
	if len(call.Params) > 0 {
		params = call.Params[0]
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var result map[string]any
	switch call.Method {
	case "account_info":
		result = map[string]any{"account_data": map[string]any{
			"Account": params["account"], "Sequence": 7, "Balance": "50000000", "OwnerCount": 1,
		}, "ledger_index": 900, "validated": true, "status": "success"}
	case "server_state":
		result = map[string]any{"state": map[string]any{"validated_ledger": map[string]any{
			"reserve_base": 10_000_000, "reserve_inc": 2_000_000}}, "status": "success"}
	case "submit":
		r.submits++
		result = map[string]any{
			"engine_result": "tesSUCCESS", "engine_result_message": "The transaction was applied.",
			"tx_json": map[string]any{"hash": fmt.Sprintf("%064X", r.submits)}, "status": "success",
		}
	case "simulate":
		if code, failed := strings.CutPrefix(r.simulateResult, "error:"); failed || r.simulateResult == "" {
			result = map[string]any{"status": "error", "error": cmp.Or(code, "unknownCmd")}
			break
		}
		payment, _ := params["tx_json"].(map[string]any)
		r.simulated = append(r.simulated, payment)
		if r.meanwhile != nil {
			r.meanwhile()
		}
		result = map[string]any{"engine_result": r.simulateResult, "applied": false, "status": "success"}
	default:
		result = map[string]any{"status": "error", "error": "unknownCmd"}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"result": result})
}

func (r *fakeRippled) sent() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.submits
}

func startFakeRippled(t *testing.T) (*fakeRippled, *NodeRPC) {
	t.Helper()
	fake := &fakeRippled{}
	server := httptest.NewServer(http.HandlerFunc(fake.serve))
	t.Cleanup(server.Close)
	node, err := NewNodeRPC(server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	return fake, node
}

// The treasury's wallet rows, which the overview reads the treasury's address from.
func (f *fixture) treasuryWallet(t *testing.T) {
	t.Helper()
	metaID := uuid.New()
	testutil.SeedCustodyRoot(t, f.db, metaID, f.blockchainID, treasuryAddress)
	mustExec(t, f.db, `
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path, created_at, updated_at)
		VALUES (?, ?, ?, 0, 'm/44h/144h/0h/0/0', now(), now())`, uuid.New(), treasuryAddress, metaID)
}

// What Home's "Ready to pay out" and New Withdrawal's "Available" show, read as the runtime role.
func (f *fixture) payableOf(t *testing.T, assetID uuid.UUID) string {
	t.Helper()
	payable := "not listed"
	fee := big.NewInt(testFeeDrops)
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		networks, err := treasurycustody.Overview(context.Background(), runtime,
			map[uuid.UUID]treasurycustody.PayoutCeiling{f.blockchainID: {Fee: fee, TokenFee: fee, LedgerFee: fee}})
		if err != nil {
			t.Fatalf("overview: %v", err)
		}
		for _, network := range networks {
			for _, asset := range network.Assets {
				if asset.AssetID == assetID {
					payable = asset.Payable
				}
			}
		}
	})
	return payable
}

// status/attempts/failure code or last error/intents
func (f *fixture) dryRunState(t *testing.T, id uuid.UUID) string {
	t.Helper()
	return f.scalar(t, `
		SELECT status || '/' || attempt_count || '/' || COALESCE(failure_code, last_error, '-') || '/' ||
		       (SELECT count(*) FROM signed_transaction_intents WHERE withdrawal_id = w.id)
		  FROM withdrawals AS w WHERE id = ?`, id)
}

// The fixture's payout is not due again for half a minute at least.
func (f *fixture) letsOthersPass(t *testing.T) bool {
	t.Helper()
	return f.scalar(t, `SELECT (next_attempt_at > clock_timestamp() + interval '30 seconds')::text FROM withdrawals
		WHERE id = ?`, f.withdrawalID) == "true"
}

// One cycle of the real lane over the base fixture's XRP payout, as the runtime role.
func (f *fixture) runOnce(t *testing.T, node Node) error {
	t.Helper()
	var cycleErr error
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := NewStore(runtime)
		if err != nil {
			t.Fatal(err)
		}
		worker, err := NewWorker(store, node, f.signer, WorkerConfig{
			Owner: Owner, ProviderID: "xrpl-jsonrpc", NetworkIDs: []uuid.UUID{f.blockchainID},
			LeaseDuration: LeaseDuration, LedgerWindow: LedgerWindow, FeeDrops: testFeeDrops,
		})
		if err != nil {
			t.Fatal(err)
		}
		cycleErr = worker.ProcessNext(context.Background())
	})
	return cycleErr
}

// A refusal fails by name, its asset unpayable; "not now", no answer and a short treasury wait unspent; no simulate: state decides.
func TestTheNodesDryRunDecidesEveryXRPLPayoutBeforeItIsSigned(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, answer, want string
		submits            int
		unpayable          bool
	}{
		{"it passes", "tesSUCCESS", "broadcast/1/-/1", 1, false},
		{"a node without simulate", "", "broadcast/1/-/1", 1, false},
		{"a node that will not run it", "error:invalidParams", "broadcast/1/-/1", 1, false},
		{"it would burn its fee", "tecPATH_DRY", "failed/1/" + treasurycustody.NodeRefusesTransfer + "/0", 0, true},
		{"its destination refuses it", "tecNO_DST_INSUF_XRP", "failed/1/destination_account_below_reserve/0", 0, false},
		{"it is malformed", "temBAD_AMOUNT", "failed/1/" + treasurycustody.NodeRefusesTransfer + "/0", 0, true},
		{"the fee is short under load", "telINSUF_FEE_P", "queued/0/rpc_estimate_failed/0", 0, false},
		{"it would queue", "terQUEUED", "queued/0/rpc_estimate_failed/0", 0, false},
		{"it cannot be applied at once", "telCAN_NOT_QUEUE", "queued/0/rpc_estimate_failed/0", 0, false},
		{"the node is busy", "error:slowDown", "queued/0/rpc_estimate_failed/0", 0, false},
		{"a spend took the XRP", "tecUNFUNDED_PAYMENT", "queued/0/" + reserveHeldBackCode + "/0", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.treasuryWallet(t)
			fake, node := startFakeRippled(t)
			fake.simulateResult = tc.answer

			cycleErr := f.runOnce(t, node)

			if got := f.dryRunState(t, f.withdrawalID); got != tc.want || fake.sent() != tc.submits {
				t.Fatalf("payout %s with %d submit(s) (the cycle answered %v), want %s with %d",
					got, fake.sent(), cycleErr, tc.want, tc.submits)
			}
			if payable := f.payableOf(t, f.assetID); (payable == "0") != tc.unpayable {
				t.Fatalf("XRP payable %s, want unpayable %v", payable, tc.unpayable)
			}
			// The merchant reads the failure message; the node's answer goes to the log.
			if message := f.scalar(t, `SELECT COALESCE(failure_message, '-') FROM withdrawals WHERE id = ?`,
				f.withdrawalID); tc.unpayable && message != treasurycustody.NodeRefusesTransferMessage {
				t.Fatalf("failure message %q, want the fixed one", message)
			}
			// "Not now" and a short treasury wait long enough for the payouts behind it to be claimed meanwhile.
			if strings.HasPrefix(tc.answer, "te") && strings.HasPrefix(tc.want, "queued/") && !f.letsOthersPass(t) {
				t.Fatal("a payout the node takes only later is due again at once")
			}
		})
	}
}

// 0.5 XRP to an address with no account zeroed XRP's ready to pay out. A refusal for the destination's
// sake fails that payout alone, says what to change, and leaves the asset payable.
func TestADryRunRefusedForItsDestinationFailsThatPayoutAlone(t *testing.T) {
	t.Parallel()
	for answer, want := range map[string]struct{ code, says string }{
		"tecNO_DST_INSUF_XRP": {"destination_account_below_reserve", "at least the network's base reserve"},
		"tecNO_DST":           {"destination_account_not_found", "does not exist"},
		"tecDST_TAG_NEEDED":   {"destination_tag_required", "destination tag"},
		"tecNO_PERMISSION":    {"destination_refuses_the_sender", "senders it has authorized"},
	} {
		t.Run(answer, func(t *testing.T) {
			f := newFixture(t)
			f.treasuryWallet(t)
			fake, node := startFakeRippled(t)
			fake.simulateResult = answer

			cycleErr := f.runOnce(t, node)

			if got := f.dryRunState(t, f.withdrawalID); got != "failed/1/"+want.code+"/0" || fake.sent() != 0 {
				t.Fatalf("payout %s with %d submit(s) (the cycle answered %v), want failed/1/%s/0 unsent",
					got, fake.sent(), cycleErr, want.code)
			}
			if message := f.scalar(t, `SELECT failure_message FROM withdrawals WHERE id = ?`,
				f.withdrawalID); !strings.Contains(message, want.says) || strings.Contains(message, answer) {
				t.Fatalf("failure message %q, want ours naming %q and not the node's answer", message, want.says)
			}
			if refused := f.scalar(t, `SELECT EXISTS (SELECT 1 FROM treasury_transfer_refusals
				 WHERE blockchain_id = ?)::text`, f.blockchainID); refused != "false" {
				t.Fatal("one destination's refusal was recorded as the asset's")
			}
			if payable := f.payableOf(t, f.assetID); payable == "0" {
				t.Fatal("XRP reads unpayable after one destination refused a payout")
			}
		})
	}
}

// The ledger takes no payment to its own sender. The payout fails before the node is asked: one without simulate would
// let it be signed, and one with it would answer for the asset, zeroing XRP's ready to pay out.
func TestAPayoutToTheTreasuryItselfFailsUnsigned(t *testing.T) {
	t.Parallel()
	for name, answer := range map[string]string{"a node without simulate": "", "a node that runs it": "temREDUNDANT"} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.treasuryWallet(t)
			mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = now() + interval '1 hour' WHERE id = ?`,
				f.withdrawalID)
			toItself := uuid.New()
			mustExec(t, f.db, `
				INSERT INTO withdrawals (id, blockchain_id, chain_asset_id, amount, destination_type,
					destination_address, fee_policy, status, next_attempt_at, requested_by, external_id)
				VALUES (?, ?, ?, 5, 'address', ?, 'normal', 'queued', now(), 'xrpl-test', 'to-the-treasury')`,
				toItself, f.blockchainID, f.assetID, treasuryAddress)
			fake, node := startFakeRippled(t)
			fake.simulateResult = answer

			cycleErr := f.runOnce(t, node)

			if got := f.dryRunState(t, toItself); got != "failed/1/destination_is_the_treasury/0" || fake.sent() != 0 {
				t.Fatalf("payout %s with %d submit(s) (the cycle answered %v), want failed/1/destination_is_the_treasury/0 "+
					"unsent", got, fake.sent(), cycleErr)
			}
			if message := f.scalar(t, `SELECT failure_message FROM withdrawals WHERE id = ?`,
				toItself); !strings.Contains(message, "to its own sender") || !strings.Contains(message, "paid no fee") {
				t.Fatalf("failure message %q, want what the ledger refuses and that nothing was paid", message)
			}
			if payable := f.payableOf(t, f.assetID); payable == "0" {
				t.Fatal("XRP reads unpayable after one payout to the treasury itself")
			}
		})
	}
}

// A refusal leaves its asset unpayable only until a payout of it passes.
func TestAnAssetTheNodeRefusedIsPayableAgainOnceAPayoutOfItPasses(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.treasuryWallet(t)
	fake, node := startFakeRippled(t)
	fake.simulateResult = "tecPATH_DRY"

	lastErr := f.runOnce(t, node)
	if got := f.dryRunState(t, f.withdrawalID); got != "failed/1/"+treasurycustody.NodeRefusesTransfer+"/0" ||
		fake.sent() != 0 {
		t.Fatalf("payout %s with %d submit(s) (the cycle answered %v), want failed by name, unsigned",
			got, fake.sent(), lastErr)
	}
	if payable := f.payableOf(t, f.assetID); payable != "0" {
		t.Fatalf("XRP payable %s after the refusal, want 0", payable)
	}

	fake.mu.Lock()
	fake.simulateResult = "tesSUCCESS"
	fake.mu.Unlock()
	next := f.seedPayout(t, "1")
	lastErr = f.runOnce(t, node)
	if got := f.dryRunState(t, next); got != "broadcast/1/-/1" {
		t.Fatalf("the next payout is %s (the cycle answered %v), want sent", got, lastErr)
	}
	// 50 XRP less the 12 of the reserve, the 1 in flight, its fee and the next payout's.
	if payable := f.payableOf(t, f.assetID); payable != "36.999976" {
		t.Fatalf("XRP payable %s once a payout passed, want 36.999976", payable)
	}
}

// A passing dry run lifts a refusal recorded before it, never one another worker recorded while it ran.
func TestAPassingXRPLDryRunLiftsOnlyARefusalRecordedBeforeIt(t *testing.T) {
	t.Parallel()
	for _, during := range []bool{false, true} {
		t.Run(fmt.Sprintf("recorded during it %t", during), func(t *testing.T) {
			f := newFixture(t)
			refuse := func() {
				if err := treasurycustody.RecordTransferRefusal(context.Background(), f.db, f.blockchainID,
					f.assetID); err != nil {
					t.Error(err)
				}
			}
			refuse()
			fake, node := startFakeRippled(t)
			fake.simulateResult = "tesSUCCESS"
			if during {
				fake.meanwhile = refuse
			}
			if err := f.runOnce(t, node); err != nil || fake.sent() != 1 || len(fake.simulated) != 1 {
				t.Fatalf("premise: %d submit(s) after %d dry run(s), the cycle answered %v; want one of each",
					fake.sent(), len(fake.simulated), err)
			}
			if refused := f.scalar(t, `SELECT EXISTS (SELECT 1 FROM treasury_transfer_refusals
				 WHERE blockchain_id = ? AND chain_asset_id = ?)::text`, f.blockchainID, f.assetID); refused != fmt.Sprint(during) {
				t.Fatalf("XRP marked refused %s after a passing dry run, want %t", refused, during)
			}
		})
	}
}

// A dry run the node did not run checked nothing: the payout goes out as before, and the refusal stays.
func TestAnXRPLDryRunTheNodeDidNotRunLiftsNoRefusal(t *testing.T) {
	t.Parallel()
	for _, answer := range []string{"error:unknownCmd", "error:notImpl"} {
		t.Run(answer, func(t *testing.T) {
			f := newFixture(t)
			if err := treasurycustody.RecordTransferRefusal(context.Background(), f.db, f.blockchainID,
				f.assetID); err != nil {
				t.Fatal(err)
			}
			fake, node := startFakeRippled(t)
			fake.simulateResult = answer
			if err := f.runOnce(t, node); err != nil || fake.sent() != 1 {
				t.Fatalf("%d submit(s), the cycle answered %v; want the payout sent unchecked", fake.sent(), err)
			}
			if refused := f.scalar(t, `SELECT EXISTS (SELECT 1 FROM treasury_transfer_refusals
				 WHERE blockchain_id = ? AND chain_asset_id = ?)::text`, f.blockchainID, f.assetID); refused != "true" {
				t.Fatal("a node without simulate lifted XRP's refusal")
			}
		})
	}
}

// The node runs the payment the lane signs, less what a dry run must leave to the node.
func TestTheNodeRunsThePaymentTheLaneSigns(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	fake, node := startFakeRippled(t)
	fake.simulateResult = "tesSUCCESS"

	if err := f.runOnce(t, node); err != nil || fake.sent() != 1 || len(fake.simulated) != 1 {
		t.Fatalf("%d submit(s) and %d simulation(s), the cycle answered %v; want one of each",
			fake.sent(), len(fake.simulated), err)
	}
	simulated, signed := fake.simulated[0], f.signer.seen
	for _, field := range []string{"TransactionType", "Account", "Destination", "Amount", "Fee"} {
		if simulated[field] != signed[field] {
			t.Fatalf("simulated %s = %v, signed %v", field, simulated[field], signed[field])
		}
	}
	if tag, ok := simulated["DestinationTag"].(float64); !ok || uint32(tag) != signed["DestinationTag"] {
		t.Fatalf("simulated DestinationTag %v, signed %v", simulated["DestinationTag"], signed["DestinationTag"])
	}
	for _, field := range []string{"Sequence", "LastLedgerSequence", "SigningPubKey", "TxnSignature"} {
		if _, present := simulated[field]; present {
			t.Fatalf("the dry run carried %s; the node fills it, or refuses a signed one", field)
		}
	}
}

// A busy node is no answer, so the payout waits; one that will not run simulate leaves it to the reserve.
func TestAnXRPLNodeThatCannotRunTheDryRunNowIsNoAnswer(t *testing.T) {
	t.Parallel()
	for code, busy := range map[string]bool{
		"slowDown": true, "tooBusy": true, "noNetwork": true, "noCurrent": true, "noClosed": true, "notSynced": true,
		"notReady": true, "amendmentBlocked": true, "unlBlocked": true, "wrongNetwork": true, "failedToForward": true,
		"internal":   true,
		"unknownCmd": false, "notImpl": false, "invalidParams": false, "invalidTransaction": false,
		"transactionSigned": false, "srcActNotFound": false,
	} {
		t.Run(code, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, `{"result":{"status":"error","error":"`+code+`","error_message":"x"}}`)
			}))
			t.Cleanup(server.Close)
			node, err := NewNodeRPC(server.URL, server.Client())
			if err != nil {
				t.Fatal(err)
			}
			result, err := node.Simulate(context.Background(), map[string]any{"TransactionType": "Payment"})
			if (err != nil) != busy || result != "" {
				t.Fatalf("Simulate = %q, %v; want no answer %v", result, err, busy)
			}
		})
	}
}

// A proxy's 403 is a node without simulate; any other HTTP failure is no answer.
func TestAnXRPLProxyThatWithholdsTheDryRunIsANodeWithoutIt(t *testing.T) {
	t.Parallel()
	for status, withheld := range map[int]bool{
		http.StatusForbidden: true, http.StatusTooManyRequests: false, http.StatusServiceUnavailable: false,
	} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(status)
				_, _ = io.WriteString(w, "blocked")
			}))
			t.Cleanup(server.Close)
			node, err := NewNodeRPC(server.URL, server.Client())
			if err != nil {
				t.Fatal(err)
			}
			result, err := node.Simulate(context.Background(), map[string]any{"TransactionType": "Payment"})
			if result != "" || (err == nil) != withheld {
				t.Fatalf("Simulate = %q, %v; want a node without simulate %v", result, err, withheld)
			}
		})
	}
}

// The gate's server still shows the treasury's XRP and simulate's has it spent, for more cycles than a payout has
// attempts: it only waits, so it never fails for them.
func TestAnXRPLPayoutThatWaitsForTheTreasuryKeepsItsAttempts(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	fake, node := startFakeRippled(t)
	fake.simulateResult = "tecUNFUNDED_PAYMENT"
	const cycles = 11 // withdrawals.max_attempts and one more
	for range cycles {
		mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp() WHERE id = ?`, f.withdrawalID)
		_ = f.runOnce(t, node)
	}
	if got, want := f.dryRunState(t, f.withdrawalID), "queued/0/"+reserveHeldBackCode+"/0"; got != want ||
		len(fake.simulated) != cycles {
		t.Fatalf("the payout is %s after %d dry runs, want %s after %d", got, len(fake.simulated), want, cycles)
	}
}

// Another replica's payout signs between the claim's gate and the fence: the later one waits, its attempt unspent.
func TestAnXRPLPayoutTheFenceRefusesKeepsItsAttempt(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	fake, node := startFakeRippled(t)
	fake.simulateResult = "tesSUCCESS"
	fake.meanwhile = func() { f.copies(t, f.withdrawalID, 1, "12.5", "30") }
	cycleErr := f.runOnce(t, node)
	if got, want := f.dryRunState(t, f.withdrawalID), "queued/0/"+reserveHeldBackCode+"/0"; got != want ||
		len(fake.simulated) != 1 {
		t.Fatalf("the payout is %s after %d dry run(s) (the cycle answered %v), want %s after one", got,
			len(fake.simulated), cycleErr, want)
	}
	if !f.letsOthersPass(t) {
		t.Fatal("a payout the fence refused is due again at once")
	}
}

// Four payouts simulate finds the treasury short for wait past the lane's next cycles, 5 seconds apart, so the one
// behind them that it can pay goes out in the fifth.
func TestShortXRPLPayoutsLetTheOneBehindThemOut(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.copies(t, f.withdrawalID, 3, "12.5", "")
	f.copies(t, f.withdrawalID, 1, "0.1", "")
	const behind = `SELECT id FROM withdrawals WHERE amount = 0.1`
	fake, node := startFakeRippled(t)
	fake.simulateResult = "tecUNFUNDED_PAYMENT"
	fake.meanwhile = func() {
		if f.scalar(t, `SELECT status FROM withdrawals WHERE id = (`+behind+`)`) != "queued" {
			fake.simulateResult = "tesSUCCESS"
		}
	}
	for range 5 {
		_ = f.runOnce(t, node)
		mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = next_attempt_at - interval '5 seconds'`)
	}
	if got := f.dryRunState(t, uuid.MustParse(f.scalar(t, behind))); got != "broadcast/1/-/1" {
		t.Fatalf("the payout behind four short ones is %s after five cycles, want it sent", got)
	}
}
