package xrpl

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	addresscodec "github.com/Peersyst/xrpl-go/address-codec"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/chainsync/scan"
	chainxrpl "fiatless/internal/chainsync/xrpl"
	"fiatless/internal/historybackfill"
)

// Addresses are derived rather than pasted so every one carries a real
// base58check checksum on the ripple alphabet; a hand-typed literal that failed
// validation would look like an adapter bug.
var (
	walletAddress = mustTestAddress(0x01)
	otherAddress  = mustTestAddress(0x02)
	thirdAddress  = mustTestAddress(0x03)
)

func mustTestAddress(seed byte) string {
	accountID := make([]byte, 20)
	accountID[19] = seed
	address, err := addresscodec.EncodeAccountIDToClassicAddress(accountID)
	if err != nil {
		panic(err)
	}
	return address
}

// testHash mimics rippled, which returns hashes as UPPERCASE bare hex.
func testHash(seed byte) string {
	raw := make([]byte, 32)
	raw[31] = seed
	return strings.ToUpper(hex.EncodeToString(raw))
}

type discoveryCall struct {
	minLedger, maxLedger int64
	marker               string
}

// stubDiscovery serves a scripted page sequence and records the exact range and
// marker each call was made with. The record is the point: it is how the
// boundary test proves the ceiling never moved.
// testFloorLedger is this fixture's completeness contract: the node must prove
// it searched from here up to the frozen boundary. It is 1 rather than mainnet's
// 32570 only so these fixtures can use small, readable ledger numbers.
const testFloorLedger int64 = 1

type stubDiscovery struct {
	pages []DiscoveryPage
	calls []discoveryCall
	err   error
	// cancel fires as the call fails, reproducing the production ordering: the
	// worker shuts down WHILE the call is in flight, so what comes back is a
	// truncated body rather than the cancellation itself.
	cancel func()
}

func (s *stubDiscovery) LedgersForAccount(
	_ context.Context, _ string, minLedger, maxLedger int64, marker json.RawMessage, _ int,
) (DiscoveryPage, error) {
	s.calls = append(s.calls, discoveryCall{
		minLedger: minLedger, maxLedger: maxLedger, marker: string(marker),
	})
	if s.err != nil {
		if s.cancel != nil {
			s.cancel()
		}
		return DiscoveryPage{}, s.err
	}
	page := DiscoveryPage{}
	if len(s.pages) > 0 {
		page = s.pages[0]
		s.pages = s.pages[1:]
	}
	// A node holding the whole range answers with the range it was asked for.
	// Filling that in here rather than in every fixture keeps the completeness
	// evidence real — the tests that care about a NARROWED range say so
	// explicitly, and everything else models an archive node.
	if page.SearchedMin == 0 {
		page.SearchedMin = minLedger
	}
	if page.SearchedMax == 0 {
		page.SearchedMax = maxLedger
	}
	return page, nil
}

// stubLedgers records which ledgers were actually read, which is how the
// boundary test proves nothing above H was even fetched.
type stubLedgers struct {
	ledgers   map[uint64]scan.BlockEnvelope[chainxrpl.Observation]
	requested []uint64
	err       error
}

func (s *stubLedgers) Block(
	_ context.Context, position uint64,
) (scan.BlockEnvelope[chainxrpl.Observation], error) {
	s.requested = append(s.requested, position)
	if s.err != nil {
		return scan.BlockEnvelope[chainxrpl.Observation]{}, s.err
	}
	return s.ledgers[position], nil
}

func boundaryJSON(t *testing.T, position int64) historybackfill.Boundary {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"position":           position,
		"block_hash":         "0x" + strings.ToLower(testHash(9)),
		"checkpoint_id":      uuid.New().String(),
		"checkpoint_version": 1,
		"checkpoint_stream":  "live:xrpl:canonical:v1",
	})
	if err != nil {
		t.Fatalf("encode boundary: %v", err)
	}
	return historybackfill.Boundary(raw)
}

func testJob(
	t *testing.T, blockchainID uuid.UUID, position int64, cursor json.RawMessage,
) historybackfill.Job {
	t.Helper()
	if len(cursor) == 0 {
		cursor = json.RawMessage(`{}`)
	}
	return historybackfill.Job{
		ID: uuid.New(), BlockchainID: blockchainID, Address: walletAddress,
		Provider: ProviderRippled, Stream: StreamHistory,
		FrozenUpperBoundary: boundaryJSON(t, position),
		OpaqueCursor:        cursor, AllowlistRevision: 1, MaxAttempts: 5,
	}
}

func newTestAdapter(
	t *testing.T, discovery Discovery, ledgers LedgerSource,
) (*Adapter, uuid.UUID) {
	t.Helper()
	blockchainID := uuid.New()
	decoder, err := chainxrpl.NewDecoder(chainxrpl.Asset{ChainAssetID: uuid.New()})
	if err != nil {
		t.Fatalf("build a decoder: %v", err)
	}
	adapter, err := NewAdapter(blockchainID, discovery, ledgers, decoder,
		Config{PageSize: 2, FloorLedger: testFloorLedger})
	if err != nil {
		t.Fatalf("build the adapter: %v", err)
	}
	return adapter, blockchainID
}

func accountRoot(account, previous, final string) chainxrpl.AffectedNode {
	previousBalance, finalBalance := previous, final
	return chainxrpl.AffectedNode{
		EntryType:       chainxrpl.EntryTypeAccountRoot,
		Account:         account,
		Balance:         &finalBalance,
		PreviousBalance: &previousBalance,
	}
}

func payment(ledger uint64, from, to string, seed byte) chainxrpl.Observation {
	destination := to
	return chainxrpl.Observation{
		TxHash: testHash(seed), LedgerHash: testHash(9), LedgerIndex: ledger,
		TransactionIndex: 0, Account: from, Destination: &destination,
		TransactionType: "Payment", FeeDrops: "12",
		TransactionResult: chainxrpl.ResultSuccess,
		AffectedNodes: []chainxrpl.AffectedNode{
			accountRoot(from, "100000000", "98999988"),
			accountRoot(to, "20000000", "21000000"),
		},
	}
}

// TestTheFrozenBoundaryIsTheOnlyCeilingEverQueried is the property the whole
// bounded design rests on.
//
// Live scanning owns everything from H+1. This adapter never asks the node for
// its current validated ledger, so a head that keeps advancing during a
// multi-page import cannot widen the range — and if it could, the walk would
// never terminate on a busy account.
func TestTheFrozenBoundaryIsTheOnlyCeilingEverQueried(t *testing.T) {
	firstMarker := json.RawMessage(`{"ledger":900,"seq":1}`)
	discovery := &stubDiscovery{pages: []DiscoveryPage{
		{Ledgers: []int64{800, 900}, Marker: firstMarker},
		{Ledgers: []int64{950}},
	}}
	ledgers := &stubLedgers{ledgers: map[uint64]scan.BlockEnvelope[chainxrpl.Observation]{
		800: {Position: 800, Hash: "0x" + strings.ToLower(testHash(9)), BlockTime: time.Now().UTC()},
		900: {Position: 900, Hash: "0x" + strings.ToLower(testHash(9)), BlockTime: time.Now().UTC()},
		950: {Position: 950, Hash: "0x" + strings.ToLower(testHash(9)), BlockTime: time.Now().UTC()},
	}}
	adapter, blockchainID := newTestAdapter(t, discovery, ledgers)

	first, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil))
	if err != nil {
		t.Fatalf("first fetch: %v", err)
	}
	if first.Done {
		t.Fatal("the walk terminated while the node still held a marker")
	}
	second, err := adapter.FetchPage(
		context.Background(), testJob(t, blockchainID, 1000, first.OpaqueCursor))
	if err != nil {
		t.Fatalf("second fetch: %v", err)
	}
	if !second.Done {
		t.Fatal("the walk did not terminate when the node dropped the marker")
	}
	if len(discovery.calls) != 2 {
		t.Fatalf("discovery calls = %#v, want one per delivery", discovery.calls)
	}
	for index, call := range discovery.calls {
		if call.maxLedger != 1000 {
			t.Fatalf("call %d queried up to ledger %d, want the frozen boundary 1000; "+
				"a walk that chases the head never terminates", index, call.maxLedger)
		}
		if call.minLedger != testFloorLedger {
			t.Fatalf("call %d started at ledger %d, want the configured floor (%d); "+
				"an open-ended floor is a range the node cannot be held to",
				index, call.minLedger, testFloorLedger)
		}
	}
	// The marker advanced, which is what makes the second delivery see the pages
	// the first one did not reach.
	if discovery.calls[0].marker != "" || discovery.calls[1].marker != string(firstMarker) {
		t.Fatalf("markers = %q then %q, want an empty start then the node's own marker",
			discovery.calls[0].marker, discovery.calls[1].marker)
	}
}

// TestNewHeadActivityDoesNotMoveTheCeiling. The ceiling rides in the durable
// cursor, and it is CHECKED rather than trusted: a cursor whose ceiling is not
// this job's frozen boundary holds a marker rippled issued for a different
// range, and resuming it would ask the node to continue a walk it never started.
func TestNewHeadActivityDoesNotMoveTheCeiling(t *testing.T) {
	adapter, blockchainID := newTestAdapter(t, &stubDiscovery{}, &stubLedgers{})
	drifted, err := json.Marshal(cursor{
		Version: cursorVersion, Max: 5000, Marker: json.RawMessage(`{"seq":1}`),
	})
	if err != nil {
		t.Fatalf("encode cursor: %v", err)
	}
	_, err = adapter.FetchPage(
		context.Background(), testJob(t, blockchainID, 1000, drifted))
	var safe *historybackfill.SafeError
	if !errors.As(err, &safe) || safe.Retryable ||
		safe.Code != "history_xrpl_cursor_range_drift" {
		t.Fatalf("got %v, want a permanent range-drift SafeError", err)
	}
}

// TestLedgersAboveTheBoundaryAreNeverRead. Defence in depth: a node that ignored
// ledger_index_max would hand back ledgers live scanning still owns, and reading
// one imports a ledger the live lane is still reconciling through validation.
func TestLedgersAboveTheBoundaryAreNeverRead(t *testing.T) {
	discovery := &stubDiscovery{pages: []DiscoveryPage{{Ledgers: []int64{900, 1200}}}}
	ledgers := &stubLedgers{ledgers: map[uint64]scan.BlockEnvelope[chainxrpl.Observation]{
		900:  {Position: 900, Hash: "0x" + strings.ToLower(testHash(9)), BlockTime: time.Now().UTC()},
		1200: {Position: 1200, Hash: "0x" + strings.ToLower(testHash(9)), BlockTime: time.Now().UTC()},
	}}
	adapter, blockchainID := newTestAdapter(t, discovery, ledgers)

	if _, err := adapter.FetchPage(
		context.Background(), testJob(t, blockchainID, 1000, nil)); err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if len(ledgers.requested) != 1 || ledgers.requested[0] != 900 {
		t.Fatalf("read %v, want exactly ledger 900", ledgers.requested)
	}
}

// TestOnlyThisWalletsTransactionsAreImported. An XRPL ledger carries everyone's
// transactions, so without this filter a backfill for one deposit address would
// import the whole chain into the project's ledger.
func TestOnlyThisWalletsTransactionsAreImported(t *testing.T) {
	discovery := &stubDiscovery{pages: []DiscoveryPage{{Ledgers: []int64{900}}}}
	ledgers := &stubLedgers{ledgers: map[uint64]scan.BlockEnvelope[chainxrpl.Observation]{
		900: {
			Position: 900, Hash: "0x" + strings.ToLower(testHash(9)),
			BlockTime: time.Now().UTC(),
			Observations: []chainxrpl.Observation{
				payment(900, otherAddress, walletAddress, 0x21),
				payment(900, otherAddress, thirdAddress, 0x22),
			},
		},
	}}
	adapter, blockchainID := newTestAdapter(t, discovery, ledgers)

	page, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil))
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if !page.Done {
		t.Fatal("a fully drained range did not terminate")
	}
	batch, ok := page.Payload.(canonical.Batch)
	if !ok {
		t.Fatalf("payload is %T, want canonical.Batch", page.Payload)
	}
	if len(batch.Transactions) != 1 {
		t.Fatalf("imported %d transactions, want only this wallet's 1", len(batch.Transactions))
	}
	touched := false
	for _, event := range batch.Transactions[0].Events {
		for _, effect := range event.Effects {
			if effect.Address == walletAddress {
				touched = true
			}
		}
	}
	if !touched {
		t.Fatal("the imported transaction does not touch this wallet")
	}
}

// TestAnExplicitNullMarkerEndsTheWalk. rippled omits the marker on the last
// page, but a proxy or a differently-built node may serialise it as JSON null —
// and encoding/json stores that in a json.RawMessage as the four bytes "null",
// not as nil. The decode is exercised through the real response struct rather
// than a hand-built page, because the four-byte value is exactly the detail a
// hand-built fixture would get wrong in the direction that hides the bug.
//
// Read as a live marker it is sent straight back, the identical next response
// trips the stall guard, and the wallet fails permanently at
// history_sync_status — a healthy account with an empty history, dead.
func TestAnExplicitNullMarkerEndsTheWalk(t *testing.T) {
	var decoded accountTxResult
	if err := json.Unmarshal(
		[]byte(`{"transactions":[],"marker":null}`), &decoded); err != nil {
		t.Fatalf("decode an account_tx response with a null marker: %v", err)
	}
	if len(decoded.Marker) == 0 {
		t.Fatal("a null marker decoded to an empty RawMessage; this test no longer " +
			"exercises the case it exists for")
	}
	discovery := &stubDiscovery{pages: []DiscoveryPage{{Marker: decoded.Marker}}}
	adapter, blockchainID := newTestAdapter(t, discovery, &stubLedgers{})

	page, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil))
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if !page.Done {
		t.Fatalf("cursor = %s, want the walk to end; a null marker resent to the node "+
			"comes back identical and fails the wallet permanently",
			string(page.OpaqueCursor))
	}
}

// TestAStalledMarkerIsRefused. A node that hands back the marker it was resumed
// from would make the walk repeat one page until the attempt budget is gone and
// then fail the wallet for a reason unrelated to the cause.
func TestAStalledMarkerIsRefused(t *testing.T) {
	marker := json.RawMessage(`{"seq":7}`)
	discovery := &stubDiscovery{pages: []DiscoveryPage{{Ledgers: []int64{900}, Marker: marker}}}
	adapter, blockchainID := newTestAdapter(t, discovery,
		&stubLedgers{ledgers: map[uint64]scan.BlockEnvelope[chainxrpl.Observation]{
			900: {Position: 900, Hash: "0x" + strings.ToLower(testHash(9)), BlockTime: time.Now().UTC()},
		}})
	resumed, err := json.Marshal(cursor{Version: cursorVersion, Max: 1000, Marker: marker})
	if err != nil {
		t.Fatalf("encode cursor: %v", err)
	}
	_, err = adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, resumed))
	var safe *historybackfill.SafeError
	if !errors.As(err, &safe) || safe.Retryable || safe.Code != "history_xrpl_cursor_stalled" {
		t.Fatalf("got %v, want a permanent stalled-cursor SafeError", err)
	}
}

// TestABoundaryFromAnotherChainIsRefused. A boundary frozen by a different
// scanner carries a position from a different height space; importing against it
// would apply an unrelated ceiling.
func TestABoundaryFromAnotherChainIsRefused(t *testing.T) {
	adapter, blockchainID := newTestAdapter(t, &stubDiscovery{}, &stubLedgers{})
	job := testJob(t, blockchainID, 1000, nil)
	raw, err := json.Marshal(map[string]any{
		"position": 1000, "block_hash": "0x" + strings.ToLower(testHash(9)),
		"checkpoint_id": uuid.New().String(), "checkpoint_version": 1,
		"checkpoint_stream": "live:solana:canonical:v1",
	})
	if err != nil {
		t.Fatalf("encode boundary: %v", err)
	}
	job.FrozenUpperBoundary = historybackfill.Boundary(raw)

	_, err = adapter.FetchPage(context.Background(), job)
	var safe *historybackfill.SafeError
	if !errors.As(err, &safe) || safe.Retryable {
		t.Fatalf("got %v, want a permanent SafeError", err)
	}
}

// TestProviderFailuresAreClassified. Everything-is-retryable burns a wallet's
// whole attempt budget before anyone is told about a node that genuinely rejects
// it; everything-is-permanent fails a healthy wallet on one rate limit.
func TestProviderFailuresAreClassified(t *testing.T) {
	cases := []struct {
		name      string
		cause     error
		retryable bool
	}{
		{"rate limited", &historybackfill.StatusError{Code: 429, Err: errors.New("too many requests")}, true},
		{"node rejected", &historybackfill.StatusError{Code: 400, Err: errors.New("bad request")}, false},
		{"account malformed", fmt.Errorf("%w: actMalformed", ErrAccountRejected), false},
		{"ledger pruned", errors.New("XRPL node rejected account_tx: lgrNotFound"), true},
		{"database error", &pgconn.PgError{Code: "57P01"}, true},
		{"malformed observation", chainxrpl.ErrInvalidObservation, false},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			adapter, blockchainID := newTestAdapter(t,
				&stubDiscovery{err: testCase.cause}, &stubLedgers{})
			_, err := adapter.FetchPage(
				context.Background(), testJob(t, blockchainID, 1000, nil))
			var safe *historybackfill.SafeError
			if !errors.As(err, &safe) {
				t.Fatalf("got %v, want a SafeError", err)
			}
			if safe.Retryable != testCase.retryable {
				t.Fatalf("%s classified retryable=%v, want %v (code %s)",
					testCase.name, safe.Retryable, testCase.retryable, safe.Code)
			}
		})
	}
}

// TestCancellationDoesNotConsumeAnAttempt. A cancelled context is the worker
// shutting down or a lease expiring; charging it to the wallet's failure budget
// would kill healthy wallets on every deploy.
//
// Two cases, because the transport picks between them by race. Only "reports a
// truncated body" is the one that used to strand the wallet: a body cut short by
// our own shutdown reaches the JSON decoder as "unexpected end of JSON input",
// which classifyAdapterError read as a permanent malformed observation. A
// fixture that only ever injects context.Canceled makes the right and the wrong
// answer identical and proves nothing.
func TestCancellationDoesNotConsumeAnAttempt(t *testing.T) {
	for _, testCase := range []struct {
		name        string
		providerErr error
	}{
		{"node reports the cancellation", context.Canceled},
		{"node reports a truncated body", errors.New("xrpl account_tx: malformed response: unexpected end of JSON input")},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			adapter, blockchainID := newTestAdapter(t,
				&stubDiscovery{err: testCase.providerErr, cancel: cancel}, &stubLedgers{})
			_, err := adapter.FetchPage(ctx, testJob(t, blockchainID, 1000, nil))
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("got %v, want the cancellation to reach the worker's own "+
					"errors.Is(context.Canceled) check unbroken", err)
			}
		})
	}
}

// TestTheActivationPlanNamesThisAdaptersRegisteredKey is the reachability proof.
//
// The worker claims only rows whose (blockchain, provider, stream) is a
// registered adapter key, and the activation plan is what writes that triple
// onto the row. If they drift, wallet allocation still succeeds and a durable
// job still appears — it is simply never claimed, so the wallet stays at
// history_sync_status = 'pending' forever, every sweep query skips it, and
// nothing anywhere errors.
func TestTheActivationPlanNamesThisAdaptersRegisteredKey(t *testing.T) {
	adapter, blockchainID := newTestAdapter(t, &stubDiscovery{}, &stubLedgers{})
	registry, err := historybackfill.NewRegistry(adapter)
	if err != nil {
		t.Fatalf("register the XRPL history adapter: %v", err)
	}
	plan := ActivationPlan(blockchainID, time.Minute, 5)
	if plan.BlockchainID != blockchainID {
		t.Fatalf("plan network = %s, want %s", plan.BlockchainID, blockchainID)
	}
	if len(plan.Streams) == 0 {
		t.Fatal("the activation plan enqueues no stream, so no wallet can ever complete history")
	}
	for _, stream := range plan.Streams {
		key := historybackfill.AdapterKey{
			BlockchainID: blockchainID, Provider: stream.Provider, Stream: stream.Stream,
		}
		if _, ok := registry.Adapter(key); !ok {
			t.Fatalf("activation enqueues %s but no adapter is registered for it; "+
				"every wallet on this network would stay history_sync_status='pending'", key)
		}
	}
}

// TestAPrunedNodeCannotCompleteAWallet is the completeness proof, and it is the
// difference between reading a wallet's history and believing you did.
//
// account_tx does not fail when it cannot serve the range it was given. It
// narrows the search to what the server holds, reports the narrowed bounds, and
// returns a page with no marker — which is byte-for-byte what the LAST page of a
// complete walk looks like. Accepting it marks the wallet
// history_sync_status='completed' permanently: no job re-runs, and every
// consolidation query treats that flag as proof the address was fully read.
func TestAPrunedNodeCannotCompleteAWallet(t *testing.T) {
	// The node holds only recent history: it was asked for [1, 1000] and says it
	// searched [800, 1000]. Everything this wallet did before ledger 800 is
	// invisible, and there is no marker to suggest otherwise.
	discovery := &stubDiscovery{pages: []DiscoveryPage{
		{Ledgers: nil, SearchedMin: 800, SearchedMax: 1000},
	}}
	adapter, blockchainID := newTestAdapter(t, discovery, &stubLedgers{})

	page, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil))
	var safe *historybackfill.SafeError
	if !errors.As(err, &safe) || safe.Code != "history_xrpl_range_incomplete" {
		t.Fatalf("got page %+v err %v, want a history_xrpl_range_incomplete refusal", page, err)
	}
	if page.Done {
		t.Fatal("a pruned node completed the wallet")
	}
	if !strings.Contains(safe.Error(), "800") || !strings.Contains(safe.Error(), "1000") {
		t.Fatalf("failure %q names neither the range searched nor the range needed", safe.Error())
	}
}

// TestASilentNodeCannotCompleteAWallet. A server or proxy that omits the searched
// range has told us nothing about completeness, and "nothing" must not read as
// "fine" — that is precisely the proxy-instead-of-proof this check replaces.
func TestASilentNodeCannotCompleteAWallet(t *testing.T) {
	discovery := &stubDiscovery{pages: []DiscoveryPage{{Ledgers: nil, SearchedMin: -1, SearchedMax: -1}}}
	adapter, blockchainID := newTestAdapter(t, discovery, &stubLedgers{})

	page, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil))
	var safe *historybackfill.SafeError
	if !errors.As(err, &safe) || safe.Code != "history_xrpl_range_unproven" {
		t.Fatalf("got page %+v err %v, want a history_xrpl_range_unproven refusal", page, err)
	}
	if safe.Retryable {
		t.Fatal("an unproven range was scheduled for retry; retrying re-asks a node " +
			"that has already answered, and the budget expires into a generic exhaustion")
	}
}

// TestACompleteNodeStillCompletesTheWallet is the other half of the guard: the
// refusal above must not be a blanket one. A node that searched at least the
// required range terminates the walk exactly as before.
func TestACompleteNodeStillCompletesTheWallet(t *testing.T) {
	discovery := &stubDiscovery{pages: []DiscoveryPage{
		{Ledgers: nil, SearchedMin: testFloorLedger, SearchedMax: 1200},
	}}
	adapter, blockchainID := newTestAdapter(t, discovery, &stubLedgers{})

	page, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil))
	if err != nil {
		t.Fatalf("a node covering the whole range was refused: %v", err)
	}
	if !page.Done {
		t.Fatal("a fully searched empty range did not terminate the walk")
	}
}

// TestAFloorAboveTheBoundaryIsRefused. A floor above H would make the node's
// range check unsatisfiable in one direction and meaningless in the other; it
// means the operator's floor and this network's checkpoint disagree.
func TestAFloorAboveTheBoundaryIsRefused(t *testing.T) {
	decoder, err := chainxrpl.NewDecoder(chainxrpl.Asset{ChainAssetID: uuid.New()})
	if err != nil {
		t.Fatalf("build a decoder: %v", err)
	}
	blockchainID := uuid.New()
	adapter, err := NewAdapter(blockchainID, &stubDiscovery{}, &stubLedgers{}, decoder,
		Config{PageSize: 2, FloorLedger: 5000})
	if err != nil {
		t.Fatalf("build the adapter: %v", err)
	}
	_, err = adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil))
	var safe *historybackfill.SafeError
	if !errors.As(err, &safe) || safe.Code != "history_xrpl_floor_above_boundary" {
		t.Fatalf("got %v, want history_xrpl_floor_above_boundary", err)
	}
}

// TestAnAdapterWithoutAFloorCannotBeComposed. The floor has no safe default: any
// value guessed here would be exactly the unproven assumption the check exists
// to remove, so a deployment that did not choose one must not start the lane.
func TestAnAdapterWithoutAFloorCannotBeComposed(t *testing.T) {
	decoder, err := chainxrpl.NewDecoder(chainxrpl.Asset{ChainAssetID: uuid.New()})
	if err != nil {
		t.Fatalf("build a decoder: %v", err)
	}
	if _, err := NewAdapter(uuid.New(), &stubDiscovery{}, &stubLedgers{}, decoder,
		Config{PageSize: 2}); err == nil {
		t.Fatal("an adapter composed with no floor ledger; every wallet it completes " +
			"would be a claim about history no node was ever held to")
	}
}
