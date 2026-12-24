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

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	chainxrpl "github.com/devforth/fiatless/application/backend/internal/chainsync/xrpl"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
)

// Derived addresses carry a real checksum, so a mistyped literal can never pose as an adapter bug.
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

// testFloorLedger is 1, not mainnet's 32570, only so fixtures can use small ledger numbers.
const testFloorLedger int64 = 1

type stubDiscovery struct {
	pages []DiscoveryPage
	calls []discoveryCall
	err   error
	// cancel fires as the call fails: shutdown mid-call returns a truncated body, not the cancellation.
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
	// Unless a fixture narrows it, answer with the range asked for, as an archive node does.
	if page.SearchedMin == 0 {
		page.SearchedMin = minLedger
	}
	if page.SearchedMax == 0 {
		page.SearchedMax = maxLedger
	}
	return page, nil
}

type stubLedgers struct {
	ledgers   map[uint64]scan.BlockEnvelope[chainxrpl.Observation]
	requested []uint64
	err       error
}

func (s *stubLedgers) Block(
	_ context.Context, position uint64, visit func(chainxrpl.Observation) error,
) (scan.BlockHeader, error) {
	s.requested = append(s.requested, position)
	if s.err != nil {
		return scan.BlockHeader{}, s.err
	}
	return s.ledgers[position].Replay(visit)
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

// The walk never asks for the current validated ledger, so a moving head cannot widen the range.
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
	if discovery.calls[0].marker != "" || discovery.calls[1].marker != string(firstMarker) {
		t.Fatalf("markers = %q then %q, want an empty start then the node's own marker",
			discovery.calls[0].marker, discovery.calls[1].marker)
	}
}

// A cursor whose ceiling is not this job's boundary holds a marker issued for another range.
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

func TestLedgersAboveTheBoundaryAreNeverRead(t *testing.T) {
	discovery := &stubDiscovery{pages: []DiscoveryPage{{Ledgers: []int64{1000, 1001}}}}
	ledgers := &stubLedgers{ledgers: map[uint64]scan.BlockEnvelope[chainxrpl.Observation]{
		1000: {Position: 1000, Hash: "0x" + strings.ToLower(testHash(9)), BlockTime: time.Now().UTC()},
		1001: {Position: 1001, Hash: "0x" + strings.ToLower(testHash(9)), BlockTime: time.Now().UTC()},
	}}
	adapter, blockchainID := newTestAdapter(t, discovery, ledgers)

	if _, err := adapter.FetchPage(
		context.Background(), testJob(t, blockchainID, 1000, nil)); err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if len(ledgers.requested) != 1 || ledgers.requested[0] != 1000 {
		t.Fatalf("read %v, want exactly the boundary ledger 1000: live scanning starts at 1001", ledgers.requested)
	}
}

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

// Decoded through the real response struct: a hand-built fixture would get the 4-byte "null" wrong.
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

// The transport returns either the cancellation or a body cut short by it, by race; both must reach
// the worker's errors.Is(context.Canceled) check, or every deploy costs an attempt.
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

func TestTheActivationPlanNamesThisAdaptersRegisteredKey(t *testing.T) {
	adapter, blockchainID := newTestAdapter(t, &stubDiscovery{}, &stubLedgers{})
	registry, err := historybackfill.NewRegistry(adapter)
	if err != nil {
		t.Fatalf("register the XRPL history adapter: %v", err)
	}
	plan := EnrollmentPlan(blockchainID, time.Minute, 5)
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

// account_tx narrows an unservable range instead of failing, and its last page then looks complete.
func TestAPrunedNodeCannotCompleteAWallet(t *testing.T) {
	// Asked for [1, 1000], the node says it searched [800, 1000], with no marker.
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

// No searched range proves nothing, and "nothing" must not read as "fine".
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
