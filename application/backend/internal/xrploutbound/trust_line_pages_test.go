package xrploutbound

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/withdrawalreaper"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const pagedLedger = 950

// rippled counts every owner-directory entry against account_lines' limit and filters by peer only afterwards, so an
// account with more objects than one page answers a marker even for one line. paged names such accounts: their
// first page holds a marker and no line, and the line comes on the next page, asked with that marker at that ledger.
type pagedRippled struct {
	mu      sync.Mutex
	paged   map[string]bool
	lines   map[string][2]string // account -> {balance, limit} of its USD line to issuerAddress
	calls   int
	submits int
	// The issuer's AccountRoot.
	issuerFlags, transferRate uint32
	issuerSequence            uint32
	issuerUnreadable          bool
	// Accounts whose line carries the issuer's NoRipple.
	noRipple map[string]bool
	// simulate's engine result; empty answers unknownCmd, as a node before rippled 2.4 does, and "error:<code>" that error.
	simulateResult string
	simulated      []map[string]any
	// What another worker does while the node runs it.
	meanwhile func()
}

func (r *pagedRippled) serve(w http.ResponseWriter, req *http.Request) {
	body, _ := io.ReadAll(req.Body)
	var call struct {
		Method string           `json:"method"`
		Params []map[string]any `json:"params"`
	}
	_ = json.Unmarshal(body, &call)
	params := map[string]any{}
	if len(call.Params) > 0 {
		params = call.Params[0]
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	refused := map[string]any{"status": "error", "error": "invalidParams"}
	var result map[string]any
	switch call.Method {
	case "account_info":
		data := map[string]any{"Account": params["account"], "Sequence": 7, "Balance": "50000000", "OwnerCount": 1}
		result = map[string]any{"account_data": data, "ledger_index": 900, "validated": true, "status": "success"}
		if params["account"] == issuerAddress {
			data["Flags"], data["TransferRate"], data["Sequence"] = r.issuerFlags, r.transferRate, r.issuerSequence
			// Read beside a line, at that line's ledger.
			if params["ledger_index"] != float64(pagedLedger) || r.issuerUnreadable {
				result = refused
			}
		}
	case "server_state":
		result = map[string]any{"state": map[string]any{"validated_ledger": map[string]any{
			"reserve_base": 10_000_000, "reserve_inc": 2_000_000}}, "status": "success"}
	case "account_lines":
		r.calls++
		account, _ := params["account"].(string)
		lines := []map[string]any{}
		if line, ok := r.lines[account]; ok && params["peer"] == issuerAddress {
			lines = append(lines, map[string]any{
				"account": issuerAddress, "currency": "USD", "balance": line[0], "limit": line[1],
				"limit_peer": "0", "quality_in": 0, "quality_out": 0,
				"freeze": false, "freeze_peer": false, "peer_authorized": false,
				"no_ripple_peer": r.noRipple[account],
			})
		}
		page := map[string]any{"account": account, "ledger_index": pagedLedger, "validated": true, "status": "success"}
		marker, paging := params["marker"]
		switch {
		case r.calls > 100:
			result = refused
		case !r.paged[account]:
			page["lines"] = lines
			result = page
		case !paging:
			page["lines"], page["limit"], page["marker"] = []map[string]any{}, 400, "page-2"
			result = page
		case marker != "page-2" || params["ledger_index"] != float64(pagedLedger):
			// A marker names a place in one ledger's directory.
			result = refused
		default:
			page["lines"], page["limit"] = lines, 400
			result = page
		}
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

func (r *pagedRippled) sent() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.submits
}

func startPagedRippled(t *testing.T, paged ...string) (*pagedRippled, *NodeRPC) {
	t.Helper()
	fake := &pagedRippled{
		paged: map[string]bool{},
		lines: map[string][2]string{
			treasuryAddress:    {exactIssuedAmount, exactIssuedAmount},
			destinationAddress: {"0", "10000000000000000"},
		},
		issuerSequence: 7,
		noRipple:       map[string]bool{},
	}
	for _, account := range paged {
		fake.paged[account] = true
	}
	server := httptest.NewServer(http.HandlerFunc(fake.serve))
	t.Cleanup(server.Close)
	node, err := NewNodeRPC(server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	return fake, node
}

// status/attempts/last_error/active holds/intents/fence
func (f *fixture) payoutState(t *testing.T, id uuid.UUID) string {
	t.Helper()
	return f.scalar(t, `
		SELECT status || '/' || attempt_count || '/' || COALESCE(last_error, '-') || '/' ||
		       (SELECT count(*) FROM withdrawal_reservations WHERE withdrawal_id = w.id AND status = 'active') || '/' ||
		       (SELECT count(*) FROM signed_transaction_intents WHERE withdrawal_id = w.id) || '/fence=' ||
		       lease_fencing_token
		  FROM withdrawals AS w WHERE id = ?`, id)
}

// The real payout cycle and exhaustion reaper, as the runtime role, with every row due each cycle.
func (f *issuedFixture) runLane(t *testing.T, node Node, cycles int) (lastErr error) {
	t.Helper()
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
		reaper, err := withdrawalreaper.NewStore(runtime)
		if err != nil {
			t.Fatal(err)
		}
		for range cycles {
			mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp()
				 WHERE status = 'queued' AND id <> ?`, f.fixture.withdrawalID)
			lastErr = worker.ProcessNext(context.Background())
			if _, err := reaper.FailExhausted(context.Background(), []uuid.UUID{f.blockchainID}, 50); err != nil {
				t.Fatalf("reaper: %v", err)
			}
		}
	})
	return lastErr
}

// A native payout beside the issued one; the base fixture's XRP row sits on an older revision, parked.
func (f *issuedFixture) xrpPayout(t *testing.T) uuid.UUID {
	t.Helper()
	mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = now() + interval '10 years' WHERE id = ?`,
		f.fixture.withdrawalID)
	payout := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, amount,
			destination_type, destination_address, destination_tag, fee_policy, status, max_attempts,
			next_attempt_at, requested_by, created_at, updated_at, external_id
		) VALUES (?, ?, ?, 12.5, 'address', ?, 42, 'normal', 'queued', 10,
			now(), 'xrpl-test', now(), now(), gen_random_uuid()::text)`,
		payout, f.blockchainID, f.assetID, destinationAddress)
	return payout
}

// A stranger's TrustSet or Check toward the treasury links into its owner directory at the stranger's reserve.
func TestEveryXRPLPayoutIsPaidWhileTheTreasuryHoldsManyLedgerObjects(t *testing.T) {
	t.Parallel()
	for name, paged := range map[string][]string{"one page": nil, "two pages": {treasuryAddress}} {
		t.Run(name, func(t *testing.T) {
			f := newIssuedFixture(t, false)
			xrp := f.xrpPayout(t)
			fake, node := startPagedRippled(t, paged...)

			lastErr := f.runLane(t, node, 4)

			usd, native := f.payoutState(t, f.withdrawalID), f.payoutState(t, xrp)
			if !strings.HasPrefix(usd, "broadcast/1/") || !strings.HasPrefix(native, "broadcast/1/") {
				t.Fatalf("USD payout %s and XRP payout %s after 4 cycles (submits %d, last error %v), "+
					"want both sent on their first attempt", usd, native, fake.sent(), lastErr)
			}
		})
	}
}

// A last page may carry marker: null; a node handing back the marker it was asked with would be walked forever.
func TestTheTrustLineWalkEndsOnANullMarkerAndRefusesAStalledOne(t *testing.T) {
	t.Parallel()
	for name, testCase := range map[string]struct{ second, wantErr string }{
		"a null marker ends the walk":  {second: `null`},
		"the marker it was asked with": {second: `"page-2"`, wantErr: "returned the marker it was asked with"},
	} {
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				call, marker := calls.Add(1), `"page-2"`
				if call > 1 {
					marker = testCase.second
				}
				if call > 5 {
					_, _ = io.WriteString(w, `{"result":{"status":"error","error":"slowDown"}}`)
					return
				}
				_, _ = fmt.Fprintf(w, `{"result":{"lines":[],"ledger_index":%d,"validated":true,"status":"success",`+
					`"marker":%s}}`, pagedLedger, marker)
			}))
			t.Cleanup(server.Close)
			node, err := NewNodeRPC(server.URL, server.Client())
			if err != nil {
				t.Fatal(err)
			}

			line, err := node.TrustLine(context.Background(), treasuryAddress, "USD", issuerAddress)

			if testCase.wantErr == "" {
				if err != nil || line.Present || line.ObservedLedger != pagedLedger || calls.Load() != 2 {
					t.Fatalf("line %+v, error %v after %d calls; want no line at ledger %d after two pages",
						line, err, calls.Load(), pagedLedger)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), testCase.wantErr) || calls.Load() != 2 {
				t.Fatalf("error %v after %d calls, want the stalled marker refused on the second page", err, calls.Load())
			}
		})
	}
}

// An exchange's wallet, or one holding many offers or tickets.
func TestAnXRPLDestinationHoldingManyLedgerObjectsIsPaid(t *testing.T) {
	t.Parallel()
	f := newIssuedFixture(t, false)
	fake, node := startPagedRippled(t, destinationAddress)

	lastErr := f.runLane(t, node, 4)

	if usd := f.payoutState(t, f.withdrawalID); !strings.HasPrefix(usd, "broadcast/1/") {
		t.Fatalf("USD payout %s after 4 cycles (submits %d, last error %v), want sent on its first attempt",
			usd, fake.sent(), lastErr)
	}
}
