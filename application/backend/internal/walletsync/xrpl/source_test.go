package xrpl

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	addresscodec "github.com/Peersyst/xrpl-go/address-codec"
	"github.com/google/uuid"

	"fiatless/internal/models"
	"fiatless/internal/walletsync"
)

const validatedLedger = 90_000_000

var (
	ours  = mustAddress(0x01)
	other = mustAddress(0x02)
)

func mustAddress(seed byte) string {
	accountID := make([]byte, 20)
	accountID[19] = seed
	address, err := addresscodec.EncodeAccountIDToClassicAddress(accountID)
	if err != nil {
		panic(err)
	}
	return address
}

// nodeHash is rippled's spelling: uppercase bare hex.
func nodeHash(seed byte) string {
	raw := make([]byte, 32)
	raw[31] = seed
	return strings.ToUpper(hex.EncodeToString(raw))
}

// ledgerHash is this deployment's spelling: 0x-prefixed lowercase.
func ledgerHash(seed byte) string {
	return "0x" + strings.ToLower(nodeHash(seed))
}

// fakeNode is a rippled that answers `ledger` from a fixed validated index and
// `account_tx` from a scripted list of pages. Every request is recorded, so the
// tests can assert on the range and marker the source actually sent — the part a
// hand-rolled client stub would never see.
type fakeNode struct {
	server *httptest.Server
	pages  []string
	// pageErrs, when it has an entry for a call index, is returned instead of
	// pages[0] and does not consume a page.
	pageErrs  map[int]bool
	calls     int
	requests  []map[string]any
	ledgerErr bool
}

func newFakeNode(t *testing.T, pages ...string) *fakeNode {
	t.Helper()
	node := &fakeNode{pages: pages}
	node.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var envelope struct {
			Method string           `json:"method"`
			Params []map[string]any `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&envelope); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		params := map[string]any{}
		if len(envelope.Params) == 1 {
			params = envelope.Params[0]
		}
		params["method"] = envelope.Method
		node.requests = append(node.requests, params)

		w.Header().Set("Content-Type", "application/json")
		switch envelope.Method {
		case "ledger":
			if node.ledgerErr {
				fmt.Fprint(w, `{"result":{"status":"error","error":"lgrNotFound"}}`)
				return
			}
			fmt.Fprintf(w, `{"result":{"ledger_index":%d,"validated":true,"status":"success"}}`, validatedLedger)
		case "account_tx":
			call := node.calls
			node.calls++
			if node.pageErrs[call] {
				fmt.Fprint(w, `{"result":{"status":"error","error":"invalidParams","error_message":"Invalid field 'marker'."}}`)
				return
			}
			if len(node.pages) == 0 {
				fmt.Fprint(w, `{"result":{"transactions":[],"status":"success"}}`)
				return
			}
			page := node.pages[0]
			node.pages = node.pages[1:]
			fmt.Fprint(w, page)
		default:
			t.Errorf("unexpected method %q", envelope.Method)
		}
	}))
	t.Cleanup(node.server.Close)
	return node
}

func (n *fakeNode) accountTxRequests() []map[string]any {
	var out []map[string]any
	for _, request := range n.requests {
		if request["method"] == "account_tx" {
			out = append(out, request)
		}
	}
	return out
}

func newTestSource(t *testing.T, node *fakeNode, config Config) *Source {
	t.Helper()
	source, err := NewSource(
		uuid.New(), uuid.New(),
		func() ([]string, error) { return []string{ours}, nil },
		node.server.URL, node.server.Client(), config,
	)
	if err != nil {
		t.Fatalf("build the source: %v", err)
	}
	return source
}

func testJob(source *Source) walletsync.StreamJob {
	return walletsync.StreamJob{
		Stream: StreamXRPLAccountTx, WalletAddress: ours,
		TokenID: source.nativeTokenID, TokenDecimals: xrpDecimals,
	}
}

// entry builds one api_version 2 account_tx element.
func entry(hash, account, result, meta string, extraTxJSON string) string {
	return fmt.Sprintf(`{
		"hash": "%s",
		"ledger_hash": "%s",
		"ledger_index": %d,
		"close_time_iso": "2024-05-01T12:00:00Z",
		"validated": true,
		"tx_json": {"Account": "%s", "Fee": "12", "TransactionType": "Payment"%s},
		"meta": {"TransactionIndex": 3, "TransactionResult": "%s", "AffectedNodes": %s}
	}`, hash, nodeHash(0x41), validatedLedger, account, extraTxJSON, result, meta)
}

func accountRoot(account, previous, final string) string {
	return fmt.Sprintf(`{"ModifiedNode":{"LedgerEntryType":"AccountRoot",
		"FinalFields":{"Account":"%s","Balance":"%s"},
		"PreviousFields":{"Balance":"%s"}}}`, account, final, previous)
}

func page(marker string, entries ...string) string {
	body := `{"result":{"status":"success","transactions":[` + strings.Join(entries, ",") + `]`
	if marker != "" {
		body += `,"marker":` + marker
	}
	return body + `}}`
}

func fetch(t *testing.T, source *Source, cursor walletsync.Cursor) walletsync.WindowResult {
	t.Helper()
	result, err := source.FetchWindow(context.Background(), testJob(source), cursor)
	if err != nil {
		t.Fatalf("fetch window: %v", err)
	}
	return result
}

// TestFetchWindowTakesAmountsFromAffectedNodes is the money test.
//
// The fixture is a PARTIAL payment: the instruction says 5 XRP, the metadata
// says 1 XRP actually landed. Reading tx_json.Amount — the obvious, wrong,
// every-other-chain thing to do — credits this wallet four XRP it never
// received. Reverting the derivation to the Amount field turns this red.
func TestFetchWindowTakesAmountsFromAffectedNodes(t *testing.T) {
	node := newFakeNode(t, page("", entry(
		nodeHash(0x21), other, "tesSUCCESS",
		"["+accountRoot(other, "100000000", "98999988")+","+
			accountRoot(ours, "20000000", "21000000")+"]",
		fmt.Sprintf(`,"Destination":"%s","Amount":"5000000"`, ours))))
	source := newTestSource(t, node, Config{})

	result := fetch(t, source, walletsync.Cursor{})
	if len(result.Movements) != 1 {
		t.Fatalf("movements = %#v", result.Movements)
	}
	movement := result.Movements[0]
	if got := movement.Amount.String(); got != "1" {
		t.Fatalf("amount = %s, want 1 (the delivered delta, not the instructed 5)", got)
	}
	if movement.Type != models.TransactionTypeDeposit {
		t.Fatalf("type = %s", movement.Type)
	}
	// The fee was paid by the sender. Charging a payee their payer's costs is a
	// quiet way to make every deposit row wrong.
	if !movement.Fee.IsZero() {
		t.Fatalf("fee = %s, want zero on a received payment", movement.Fee)
	}
	// rippled says uppercase bare hex; every hash in this database is
	// 0x-prefixed lowercase, enforced by CHECK (tx_hash ~ '^0x[0-9a-f]{64}$').
	if movement.TxID != ledgerHash(0x21) {
		t.Fatalf("tx id = %s, want %s", movement.TxID, ledgerHash(0x21))
	}
	if movement.LedgerAddress != ours {
		t.Fatalf("ledger address = %s", movement.LedgerAddress)
	}
	if movement.BlockTime == nil || movement.BlockTime.Format("2006-01-02T15:04:05Z") != "2024-05-01T12:00:00Z" {
		t.Fatalf("block time = %v, want the ledger close time", movement.BlockTime)
	}
	if !result.Done || result.Next.LastBlockNumber == nil || *result.Next.LastBlockNumber != validatedLedger {
		t.Fatalf("next = %#v, done = %v", result.Next, result.Done)
	}
}

// TestFetchWindowRecordsFailedTransactionFeeBurn pins the arm that looks wrong.
//
// A tec-coded transaction moved no money on purpose, but it IS in the ledger and
// it DID burn the fee. Adding the obvious `if result != tesSUCCESS { continue }`
// leaves this wallet's balance permanently higher than the chain's — and turns
// this test red.
func TestFetchWindowRecordsFailedTransactionFeeBurn(t *testing.T) {
	node := newFakeNode(t, page("", entry(
		nodeHash(0x22), ours, "tecUNFUNDED_PAYMENT",
		"["+accountRoot(ours, "20000000", "19999988")+"]",
		fmt.Sprintf(`,"Destination":"%s","Amount":"5000000"`, other))))
	source := newTestSource(t, node, Config{})

	result := fetch(t, source, walletsync.Cursor{})
	if len(result.Movements) != 1 {
		t.Fatalf("a failed transaction still burns its fee; movements = %#v", result.Movements)
	}
	movement := result.Movements[0]
	if got := movement.Amount.String(); got != "-0.000012" {
		t.Fatalf("amount = %s, want the -12 drop fee burn", got)
	}
	if movement.Type != models.TransactionTypeWithdraw {
		t.Fatalf("type = %s", movement.Type)
	}
	// Fee is informational here — the balance is SUM(amount) and the burn is
	// already inside the delta above, so this must never be added to it.
	if got := movement.Fee.String(); got != "0.000012" {
		t.Fatalf("fee = %s", got)
	}
}

// TestFetchWindowIgnoresIssuedCurrencyTransactions proves an IOU-only transfer
// contributes NOTHING — not a zero-amount movement, not an error that would
// wedge the stream on a wallet someone happens to send USD to.
func TestFetchWindowIgnoresIssuedCurrencyTransactions(t *testing.T) {
	rippleState := fmt.Sprintf(`{"ModifiedNode":{"LedgerEntryType":"RippleState",
		"FinalFields":{"Balance":{"currency":"USD","issuer":"%[1]s","value":"5"}},
		"PreviousFields":{"Balance":{"currency":"USD","issuer":"%[1]s","value":"3"}}}}`, other)
	node := newFakeNode(t, page("", entry(
		nodeHash(0x23), other, "tesSUCCESS",
		"["+accountRoot(other, "100000000", "99999988")+","+rippleState+"]",
		fmt.Sprintf(`,"Destination":"%s"`, ours))))
	source := newTestSource(t, node, Config{})

	result := fetch(t, source, walletsync.Cursor{})
	if len(result.Movements) != 0 {
		t.Fatalf("issued currency leaked into the ledger: %#v", result.Movements)
	}
	if !result.Done {
		t.Fatal("an IOU-only page must still complete the stream")
	}
}

// TestFetchWindowRefusesUnvalidatedEntries guards the one thing that cannot be
// undone: a validated XRPL ledger is final and nothing else is. Deleting the
// check, or defaulting an absent `validated` flag to true, turns this red.
func TestFetchWindowRefusesUnvalidatedEntries(t *testing.T) {
	body := entry(nodeHash(0x24), ours, "tesSUCCESS",
		"["+accountRoot(ours, "20000000", "19999988")+"]", "")

	for name, mutated := range map[string]string{
		"reported unvalidated": strings.Replace(body, `"validated": true`, `"validated": false`, 1),
		"not reported at all":  strings.Replace(body, `"validated": true,`, "", 1),
	} {
		t.Run(name, func(t *testing.T) {
			source := newTestSource(t, newFakeNode(t, page("", mutated)), Config{})
			_, err := source.FetchWindow(context.Background(), testJob(source), walletsync.Cursor{})
			if err == nil {
				t.Fatal("source recorded history from an unvalidated entry")
			}
			if !strings.Contains(err.Error(), "validat") {
				t.Fatalf("error = %q, want it to name validation", err)
			}
		})
	}
}

// TestFetchWindowBoundsTheWalkAtTheValidatedLedger asserts the range actually
// sent. A source that passed -1 as ledger_index_max would read unvalidated
// ledgers and still look perfectly healthy from the outside.
func TestFetchWindowBoundsTheWalkAtTheValidatedLedger(t *testing.T) {
	node := newFakeNode(t, page(""))
	source := newTestSource(t, node, Config{})

	resume := int64(89_000_000)
	fetch(t, source, walletsync.Cursor{LastBlockNumber: &resume})

	requests := node.accountTxRequests()
	if len(requests) != 1 {
		t.Fatalf("account_tx calls = %d", len(requests))
	}
	if got := requests[0]["ledger_index_max"]; got != float64(validatedLedger) {
		t.Fatalf("ledger_index_max = %v, want the validated index", got)
	}
	// Inclusive resume: a busy account can outrun one window inside a single
	// ledger, so re-reading the committed one is the only way not to skip the
	// remainder of it.
	if got := requests[0]["ledger_index_min"]; got != float64(resume) {
		t.Fatalf("ledger_index_min = %v, want %d", got, resume)
	}
	if _, present := requests[0]["marker"]; present {
		t.Fatal("a fresh range must not carry a marker")
	}
	// api_version 2 is what puts ledger_hash and validated on every entry. Under
	// v1 there is no per-transaction ledger_hash at all, so the canonical decoder
	// refuses every entry and this stream wedges — and no response FIXTURE can
	// catch that, because the fixture is written by this test. Only the request
	// can be asserted on.
	if got := requests[0]["api_version"]; got != float64(2) {
		t.Fatalf("api_version = %v, want 2", got)
	}
	// Oldest first: an interrupted drain must leave its unread pages at the NEW
	// end of the range, so committed progress is a true prefix.
	if got := requests[0]["forward"]; got != true {
		t.Fatalf("forward = %v, want true", got)
	}
	if got := requests[0]["binary"]; got != false {
		t.Fatalf("binary = %v; a binary page has no metadata to decode", got)
	}
	if got := requests[0]["limit"]; got != float64(accountTxPageLimit) {
		t.Fatalf("limit = %v", got)
	}
}

// TestFetchWindowRestartsTheRangeWhenTheNodeRefusesTheMarker: the marker is
// DURABLE, but it is only meaningful to the node that issued it — one
// load-balanced URL is several backends, and one that pruned the old end of the
// range refuses it. Returning that error wedges the stream forever, because the
// token outlives the failure and every later run replays the same refused
// marker. The range must restart instead.
func TestFetchWindowRestartsTheRangeWhenTheNodeRefusesTheMarker(t *testing.T) {
	node := newFakeNode(t, page("", entry(nodeHash(0x29), other, "tesSUCCESS",
		"["+accountRoot(other, "100000000", "98999988")+","+
			accountRoot(ours, "20000000", "21000000")+"]",
		fmt.Sprintf(`,"Destination":"%s"`, ours))))
	node.pageErrs = map[int]bool{0: true}
	source := newTestSource(t, node, Config{})

	resume := int64(89_000_000)
	stale := fmt.Sprintf(`{"min":%d,"max":%d,"marker":{"ledger":89000001,"seq":7}}`,
		resume, validatedLedger)
	result := fetch(t, source, walletsync.Cursor{LastBlockNumber: &resume, LastPageToken: &stale})

	requests := node.accountTxRequests()
	if len(requests) != 2 {
		t.Fatalf("account_tx calls = %d, want the refused call and one restart", len(requests))
	}
	if _, present := requests[1]["marker"]; present {
		t.Fatal("the refused marker was replayed; this stream can never recover")
	}
	if len(result.Movements) != 1 || !result.Done {
		t.Fatalf("restarted range = %#v done=%v", result.Movements, result.Done)
	}
}

// TestFetchWindowPinsTheRangeAcrossMarkerPages covers both halves of the
// pagination contract at once:
//
//   - the high-water mark is NOT committed while a marker is outstanding, so the
//     unread pages are not skipped;
//   - the resumed call reuses the range the marker was issued for rather than
//     re-reading the validated head, because a marker means nothing outside it.
func TestFetchWindowPinsTheRangeAcrossMarkerPages(t *testing.T) {
	marker := `{"ledger":89999999,"seq":7}`
	node := newFakeNode(t,
		page(marker, entry(nodeHash(0x25), other, "tesSUCCESS",
			"["+accountRoot(other, "100000000", "98999988")+","+
				accountRoot(ours, "20000000", "21000000")+"]",
			fmt.Sprintf(`,"Destination":"%s"`, ours))),
		page("", entry(nodeHash(0x26), other, "tesSUCCESS",
			"["+accountRoot(other, "98999988", "97999976")+","+
				accountRoot(ours, "21000000", "22000000")+"]",
			fmt.Sprintf(`,"Destination":"%s"`, ours))),
	)
	source := newTestSource(t, node, Config{MaxPagesPerRun: 1})

	first := fetch(t, source, walletsync.Cursor{})
	if first.Done {
		t.Fatal("a page that returned a marker is not the end of the range")
	}
	if first.Next.LastBlockNumber != nil {
		t.Fatalf("high-water committed mid-drain (%v); the unread pages would never be read",
			*first.Next.LastBlockNumber)
	}
	if first.Next.LastPageToken == nil || !strings.Contains(*first.Next.LastPageToken, `"seq":7`) {
		t.Fatalf("page token = %v, want the node's marker", first.Next.LastPageToken)
	}

	second := fetch(t, source, first.Next)
	if !second.Done || second.Next.LastBlockNumber == nil ||
		*second.Next.LastBlockNumber != validatedLedger {
		t.Fatalf("second window = %#v done=%v", second.Next, second.Done)
	}
	if len(first.Movements) != 1 || len(second.Movements) != 1 {
		t.Fatalf("movements = %d + %d", len(first.Movements), len(second.Movements))
	}

	requests := node.accountTxRequests()
	if len(requests) != 2 {
		t.Fatalf("account_tx calls = %d", len(requests))
	}
	resumed, ok := requests[1]["marker"].(map[string]any)
	if !ok || resumed["seq"] != float64(7) {
		t.Fatalf("resumed call marker = %v", requests[1]["marker"])
	}
	if requests[0]["ledger_index_min"] != requests[1]["ledger_index_min"] ||
		requests[0]["ledger_index_max"] != requests[1]["ledger_index_max"] {
		t.Fatalf("marker replayed against a different range: %v then %v", requests[0], requests[1])
	}
}

// TestFetchWindowRefusesAStaleMarker is the "wrong case refuses" rule. The
// engine lets a backfill run and the recurring run interleave on one cursor row,
// so a token can survive a commit that moved the range out from under it.
// Replaying that marker would return a page from the wrong walk; the source must
// drop it and restart the range instead.
func TestFetchWindowRefusesAStaleMarker(t *testing.T) {
	node := newFakeNode(t, page(""))
	source := newTestSource(t, node, Config{})

	// The stale range still ENDS above the cursor, so a source that replayed the
	// marker would issue a perfectly plausible-looking query with it.
	stale := `{"min":-1,"max":89900000,"marker":{"ledger":88999999,"seq":7}}`
	resume := int64(89_500_000)
	result := fetch(t, source, walletsync.Cursor{
		LastBlockNumber: &resume, LastPageToken: &stale,
	})

	requests := node.accountTxRequests()
	if len(requests) != 1 {
		t.Fatalf("account_tx calls = %d", len(requests))
	}
	if _, present := requests[0]["marker"]; present {
		t.Fatalf("a marker issued for [-1,89900000] was replayed on [%v,%v]",
			requests[0]["ledger_index_min"], requests[0]["ledger_index_max"])
	}
	if got := requests[0]["ledger_index_min"]; got != float64(resume) {
		t.Fatalf("range did not restart from the cursor: min = %v", got)
	}
	if !result.Done {
		t.Fatal("the restarted range drained in one page and should report done")
	}
}

// TestFetchWindowRefusesAnUnreadablePageToken: a token this code cannot parse
// must not be read as "no drain in progress", which would commit a high-water
// mark over pages nobody fetched.
func TestFetchWindowRefusesAnUnreadablePageToken(t *testing.T) {
	source := newTestSource(t, newFakeNode(t), Config{})
	garbage := "not json"
	_, err := source.FetchWindow(context.Background(), testJob(source),
		walletsync.Cursor{LastPageToken: &garbage})
	if err == nil {
		t.Fatal("source accepted an unreadable page token")
	}
	if !strings.Contains(err.Error(), "unreadable") {
		t.Fatalf("error = %q", err)
	}
}

// TestFetchWindowRefusesANonCanonicalWalletAddress is the guard against this
// project's most expensive bug class. XRPL classic addresses are base58check and
// case-significant: fold one and the decoded effects match NOTHING, so the
// wallet reports an empty history forever with no error anywhere. Deleting
// requireCanonical makes this test pass a lowercased address straight through
// and return zero movements — which is exactly why the assertion is on the
// error, not on the movement count.
func TestFetchWindowRefusesANonCanonicalWalletAddress(t *testing.T) {
	node := newFakeNode(t, page("", entry(nodeHash(0x27), other, "tesSUCCESS",
		"["+accountRoot(other, "100000000", "98999988")+","+
			accountRoot(ours, "20000000", "21000000")+"]",
		fmt.Sprintf(`,"Destination":"%s"`, ours))))
	source := newTestSource(t, node, Config{})

	job := testJob(source)
	job.WalletAddress = strings.ToLower(ours)
	if _, err := source.FetchWindow(context.Background(), job, walletsync.Cursor{}); err == nil {
		t.Fatal("source accepted a case-folded address; every predicate over it matches nothing")
	}
}

// TestFetchWindowStopsWhenNoLedgerHasBeenValidated: asking rippled for an
// inverted range is an error, not an empty answer.
func TestFetchWindowStopsWhenNoLedgerHasBeenValidated(t *testing.T) {
	node := newFakeNode(t)
	source := newTestSource(t, node, Config{})

	ahead := int64(validatedLedger + 1)
	result := fetch(t, source, walletsync.Cursor{LastBlockNumber: &ahead})
	if !result.Done || len(result.Movements) != 0 {
		t.Fatalf("result = %#v", result)
	}
	if len(node.accountTxRequests()) != 0 {
		t.Fatal("source queried an inverted ledger range")
	}
	if result.Next.LastBlockNumber == nil || *result.Next.LastBlockNumber != ahead {
		t.Fatalf("cursor regressed: %#v", result.Next)
	}
}

func TestFetchWindowPropagatesNodeErrors(t *testing.T) {
	node := newFakeNode(t)
	node.ledgerErr = true
	source := newTestSource(t, node, Config{})
	if _, err := source.FetchWindow(context.Background(), testJob(source), walletsync.Cursor{}); err == nil {
		t.Fatal("source ignored a rippled error returned inside a 200 response")
	}
}

func TestJobsAndConstruction(t *testing.T) {
	node := newFakeNode(t)
	source := newTestSource(t, node, Config{})
	jobs, err := source.Jobs(context.Background())
	if err != nil {
		t.Fatalf("jobs: %v", err)
	}
	if len(jobs) != 1 || jobs[0].WalletAddress != ours ||
		jobs[0].Stream != StreamXRPLAccountTx || jobs[0].TokenDecimals != xrpDecimals {
		t.Fatalf("jobs = %#v", jobs)
	}

	addresses := func() ([]string, error) { return nil, nil }
	if _, err := NewSource(uuid.Nil, uuid.New(), addresses, "http://n", node.server.Client(), Config{}); err == nil {
		t.Fatal("accepted a nil blockchain ID")
	}
	if _, err := NewSource(uuid.New(), uuid.Nil, addresses, "http://n", node.server.Client(), Config{}); err == nil {
		t.Fatal("accepted a nil token ID")
	}
	// A nil HTTP client would mean no rate limit against a shared public node.
	if _, err := NewSource(uuid.New(), uuid.New(), addresses, "http://n", nil, Config{}); err == nil {
		t.Fatal("accepted a nil HTTP client")
	}
	if _, err := NewSource(uuid.New(), uuid.New(), addresses, "  ", node.server.Client(), Config{}); err == nil {
		t.Fatal("accepted an empty node URL")
	}
}

// TestFetchWindowRefusesAnEntryWithoutACloseTime: a nil BlockTime makes the
// engine stamp the row with time.Now(), which on a BACKFILL dates a decade of
// history to the moment the wallet was imported.
func TestFetchWindowRefusesAnEntryWithoutACloseTime(t *testing.T) {
	body := strings.Replace(
		entry(nodeHash(0x28), ours, "tesSUCCESS",
			"["+accountRoot(ours, "20000000", "19999988")+"]", ""),
		`"close_time_iso": "2024-05-01T12:00:00Z",`, "", 1)
	source := newTestSource(t, newFakeNode(t, page("", body)), Config{})
	if _, err := source.FetchWindow(context.Background(), testJob(source), walletsync.Cursor{}); err == nil {
		t.Fatal("source accepted an entry with no ledger close time")
	}
}

func TestFetchWindowRejectsForeignStreams(t *testing.T) {
	source := newTestSource(t, newFakeNode(t), Config{})
	job := testJob(source)
	job.Stream = walletsync.StreamEVMTxList
	if _, err := source.FetchWindow(context.Background(), job, walletsync.Cursor{}); err == nil {
		t.Fatal("source served a stream it does not own")
	}
}
