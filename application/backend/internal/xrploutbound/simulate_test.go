package xrploutbound

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// status/attempts/failure code or last error/intents
func (f *fixture) dryRunState(t *testing.T, id uuid.UUID) string {
	t.Helper()
	return f.scalar(t, `
		SELECT status || '/' || attempt_count || '/' || COALESCE(failure_code, last_error, '-') || '/' ||
		       (SELECT count(*) FROM signed_transaction_intents WHERE withdrawal_id = w.id)
		  FROM withdrawals AS w WHERE id = ?`, id)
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

// A refusal fails by name, its asset unpayable; "not now" and no answer wait unspent; no simulate: state decides.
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
		{"a spend took the XRP", "tecUNFUNDED_PAYMENT", "queued/1/" + reserveHeldBackCode + "/0", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.treasuryWallet(t)
			fake, node := startPagedRippled(t)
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
			// "Not now" waits long enough for the payouts behind it to be claimed meanwhile.
			notNow := strings.HasPrefix(tc.answer, "te") && strings.HasPrefix(tc.want, "queued/0/")
			if notNow && f.scalar(t, `SELECT (next_attempt_at > clock_timestamp() + interval '30 seconds')::text
				 FROM withdrawals WHERE id = ?`, f.withdrawalID) != "true" {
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
			fake, node := startPagedRippled(t)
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

// A refusal leaves its asset unpayable only until a payout of it passes; the issued currency is run too.
func TestAnAssetTheNodeRefusedIsPayableAgainOnceAPayoutOfItPasses(t *testing.T) {
	t.Parallel()
	f := newIssuedFixture(t, false)
	f.treasuryWallet(t)
	fake, node := startPagedRippled(t)
	fake.simulateResult = "tecPATH_DRY"

	lastErr := f.runLane(t, node, 1)
	if got := f.dryRunState(t, f.withdrawalID); got != "failed/1/"+treasurycustody.NodeRefusesTransfer+"/0" ||
		fake.sent() != 0 {
		t.Fatalf("USD payout %s with %d submit(s) (last cycle answered %v), want failed by name, unsigned",
			got, fake.sent(), lastErr)
	}
	if payable := f.payableOf(t, f.issuedAssetID); payable != "0" {
		t.Fatalf("USD payable %s after the refusal, want 0", payable)
	}
	if payable := f.payableOf(t, f.assetID); payable == "0" {
		t.Fatal("XRP reads unpayable after a USD refusal; only the refused asset does")
	}

	fake.mu.Lock()
	fake.simulateResult = "tesSUCCESS"
	fake.mu.Unlock()
	next := f.seedIssuedWithdrawal(t, "1")
	lastErr = f.runLane(t, node, 1)
	if got := f.dryRunState(t, next); got != "broadcast/1/-/1" {
		t.Fatalf("the next USD payout is %s (last cycle answered %v), want sent", got, lastErr)
	}
	if payable := f.payableOf(t, f.issuedAssetID); payable != "9999999999999998" {
		t.Fatalf("USD payable %s once a payout passed, want the line less the one in flight", payable)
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
			fake, node := startPagedRippled(t)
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
			fake, node := startPagedRippled(t)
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
	fake, node := startPagedRippled(t)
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

// The issuer's NoRipple on both lines blocks the payment (tecPATH_DRY once signed); on one line alone it does not.
func TestAnIssuerThatBlocksRipplingBetweenTheTwoLinesFailsThePayoutBeforeSigning(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		noRipple  []string
		want      string
		submits   int
		unpayable bool
	}{
		{"on both lines", []string{treasuryAddress, destinationAddress},
			"failed/1/" + RefusalNoRipple + "/0", 0, true},
		{"on the treasury's line alone", []string{treasuryAddress}, "broadcast/1/-/1", 1, false},
		{"on the destination's line alone", []string{destinationAddress}, "broadcast/1/-/1", 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newIssuedFixture(t, false)
			f.treasuryWallet(t)
			fake, node := startPagedRippled(t)
			for _, account := range tc.noRipple {
				fake.noRipple[account] = true
			}

			lastErr := f.runLane(t, node, 1)

			if got := f.dryRunState(t, f.withdrawalID); got != tc.want || fake.sent() != tc.submits {
				t.Fatalf("USD payout %s with %d submit(s) (last cycle answered %v), want %s with %d",
					got, fake.sent(), lastErr, tc.want, tc.submits)
			}
			// The payout that went out holds the whole line, so the refusal's own mark is what tells them apart.
			if refused := f.scalar(t, `SELECT EXISTS (SELECT 1 FROM treasury_transfer_refusals
				 WHERE blockchain_id = ? AND chain_asset_id = ?)`, f.blockchainID, f.issuedAssetID); refused != fmt.Sprint(tc.unpayable) {
				t.Fatalf("USD marked refused %s, want %v", refused, tc.unpayable)
			}
		})
	}
}

// A busy node is no answer, so the payout waits; one that will not run simulate leaves it to the line state.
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

// An AMM's LP token is an issued currency whose issuer is a pseudo-account, and a pseudo-account's Sequence is 0.
func TestAPseudoAccountIssuerIsReadByItsAccount(t *testing.T) {
	t.Parallel()
	fake, node := startPagedRippled(t)
	fake.issuerSequence, fake.issuerFlags = 0, lsfDefaultRipple

	line, err := node.TrustLine(context.Background(), treasuryAddress, "USD", issuerAddress)

	if err != nil || !line.Present || line.IssuerGlobalFreeze {
		t.Fatalf("line %+v, error %v; want the line read with its issuer", line, err)
	}
}

// An answer about another account says nothing about the issuer.
func TestAnIssuerAnswerAboutAnotherAccountIsNoReading(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(request.Body)
		if strings.Contains(string(body), `"account_lines"`) {
			_, _ = io.WriteString(w, `{"result":{"lines":[{"account":"`+issuerAddress+`","currency":"USD",`+
				`"balance":"5","limit":"10"}],"ledger_index":950,"validated":true,"status":"success"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"result":{"account_data":{"Account":"`+treasuryAddress+`","Sequence":7,`+
			`"Flags":0},"ledger_index":950,"validated":true,"status":"success"}}`)
	}))
	t.Cleanup(server.Close)
	node, err := NewNodeRPC(server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}

	line, err := node.TrustLine(context.Background(), treasuryAddress, "USD", issuerAddress)

	if err == nil || !strings.Contains(err.Error(), "answered no validated account for the issuer") {
		t.Fatalf("line %+v, error %v; want the answer refused", line, err)
	}
}

// An issuer that cannot be read holds back its own currency's payouts and no other.
func TestAnIssuerThatCannotBeReadHoldsBackOnlyItsOwnCurrency(t *testing.T) {
	t.Parallel()
	f := newIssuedFixture(t, false)
	xrp := f.xrpPayout(t)
	fake, node := startPagedRippled(t)
	fake.issuerUnreadable = true

	lastErr := f.runLane(t, node, 2)

	if got := f.dryRunState(t, xrp); got != "broadcast/1/-/1" {
		t.Fatalf("XRP payout %s (last cycle answered %v), want sent while the USD issuer cannot be read", got, lastErr)
	}
	if got := f.dryRunState(t, f.withdrawalID); got != "queued/0/"+fundsHeldBackCode+"/0" {
		t.Fatalf("USD payout %s, want held back with no attempt spent", got)
	}
}
