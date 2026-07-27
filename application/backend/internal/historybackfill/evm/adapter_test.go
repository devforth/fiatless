package evm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fiatless/internal/chainsync/canonical"
	chainevm "fiatless/internal/chainsync/evm"
	"fiatless/internal/historybackfill"
	"fiatless/internal/models"
	"fiatless/pkg/services/etherscan"

	"github.com/google/uuid"
)

var (
	testBlockchainID = uuid.MustParse("10000000-0000-0000-0000-000000000001")
	testNativeID     = uuid.MustParse("20000000-0000-0000-0000-000000000001")
	testTokenID      = uuid.MustParse("20000000-0000-0000-0000-000000000002")
	testJobID        = uuid.MustParse("30000000-0000-0000-0000-000000000001")
	testProjectID    = uuid.MustParse("40000000-0000-0000-0000-000000000001")
	testDepositID    = uuid.MustParse("50000000-0000-0000-0000-000000000001")
	testWalletID     = uuid.MustParse("60000000-0000-0000-0000-000000000001")
	testCheckpointID = uuid.MustParse("70000000-0000-0000-0000-000000000001")

	testWallet    = "0x1111111111111111111111111111111111111111"
	testOther     = "0x2222222222222222222222222222222222222222"
	testContract  = "0x3333333333333333333333333333333333333333"
	testTraceFrom = "0x4444444444444444444444444444444444444444"
	testTxHash    = "0x" + strings.Repeat("a", 64)
	testBlock99   = "0x" + strings.Repeat("b", 64)
	testBlock100  = "0x" + strings.Repeat("c", 64)
	testNow       = time.Date(2026, 7, 13, 12, 0, 0, 123000000, time.UTC)
)

type staticAssetLoader struct {
	snapshot AssetSnapshot
	err      error
	calls    atomic.Int64
}

func (l *staticAssetLoader) LoadHistoryAssets(context.Context, historybackfill.Job) (AssetSnapshot, error) {
	l.calls.Add(1)
	return l.snapshot, l.err
}

type terminalVerifierStub struct {
	name   string
	verify func(context.Context, TerminalVerificationRequest) (TerminalEvidence, error)
	calls  atomic.Int64
}

func (v *terminalVerifierStub) Name() string {
	if v == nil {
		return ""
	}
	return v.name
}

func (v *terminalVerifierStub) VerifyTerminal(
	ctx context.Context,
	request TerminalVerificationRequest,
) (TerminalEvidence, error) {
	v.calls.Add(1)
	return v.verify(ctx, request)
}

func acceptingTerminalVerifier() *terminalVerifierStub {
	return &terminalVerifierStub{
		name: "test_indexed_through",
		verify: func(_ context.Context, request TerminalVerificationRequest) (TerminalEvidence, error) {
			return TerminalEvidence{
				Verifier: "test_indexed_through", Provider: request.Provider,
				ChainID: request.ChainID, IndexedThrough: request.FrozenPosition,
				BoundaryHash: request.FrozenBlockHash,
			}, nil
		},
	}
}

func testBoundary(t *testing.T) historybackfill.Boundary {
	t.Helper()
	encoded, err := json.Marshal(map[string]any{
		"position": 100, "block_hash": testBlock100,
		"checkpoint_id": testCheckpointID, "checkpoint_version": 9,
		"checkpoint_stream": "live:evm:canonical:v1",
	})
	if err != nil {
		t.Fatal(err)
	}
	return historybackfill.Boundary(encoded)
}

func testJob(t *testing.T, stream string) historybackfill.Job {
	t.Helper()
	return historybackfill.Job{
		ID: testJobID, ProjectID: testProjectID, DepositWalletID: testDepositID,
		WalletID: testWalletID, BlockchainID: testBlockchainID, Address: testWallet,
		Provider: ProviderEtherscanV2, Stream: stream, Generation: 1,
		FrozenUpperBoundary: testBoundary(t), OpaqueCursor: json.RawMessage(`{}`),
		AllowlistRevision: 7, CreatedAt: testNow.Add(-time.Minute),
	}
}

func testAdapter(
	t *testing.T,
	stream string,
	pageSize int,
	snapshot AssetSnapshot,
	handler http.HandlerFunc,
) (*Adapter, *staticAssetLoader) {
	t.Helper()
	return testAdapterWithVerifier(t, stream, pageSize, snapshot, acceptingTerminalVerifier(), handler)
}

func testAdapterWithVerifier(
	t *testing.T,
	stream string,
	pageSize int,
	snapshot AssetSnapshot,
	verifier TerminalVerifier,
	handler http.HandlerFunc,
) (*Adapter, *staticAssetLoader) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	loader := &staticAssetLoader{snapshot: snapshot}
	adapters, err := NewAdapters(
		testBlockchainID, 1, etherscan.NewClient(server.URL, "secret-key", 0, nil),
		loader, Config{
			PageSize: pageSize, TerminalVerifier: verifier,
			EnableInternalTransfers: stream == StreamTxListInternal,
		},
	)
	if err != nil {
		t.Fatalf("new adapters: %v", err)
	}
	for _, candidate := range adapters {
		if candidate.Key().Stream == stream {
			adapter := candidate.(*Adapter)
			adapter.now = func() time.Time { return testNow }
			return adapter, loader
		}
	}
	t.Fatalf("stream %s not registered", stream)
	return nil, nil
}

func nativeSnapshot() AssetSnapshot {
	native := chainevm.Asset{ChainAssetID: testNativeID, Decimals: 18}
	return AssetSnapshot{Revision: 7, Native: &native, Tokens: map[string]chainevm.Asset{}}
}

func tokenSnapshot() AssetSnapshot {
	native := chainevm.Asset{ChainAssetID: testNativeID, Decimals: 18}
	return AssetSnapshot{
		Revision: 7,
		Native:   &native,
		Tokens: map[string]chainevm.Asset{
			testContract: {ChainAssetID: testTokenID, Decimals: 6},
		},
	}
}

func writeEnvelope(w http.ResponseWriter, result string) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprintf(w, `{"status":"1","message":"OK","result":%s}`, result)
}

func writeProxy(w http.ResponseWriter, result string) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":%s}`, result)
}

func normalRow(block int64) string {
	return fmt.Sprintf(`{"blockNumber":"%d","timeStamp":"1700000000","hash":%q,"from":%q,"to":%q,"value":"1000000000000000000","gasPrice":"1000000000","isError":"0","txreceipt_status":"1","input":"0x"}`,
		block, testTxHash, testWallet, testOther)
}

func receiptJSON(blockHex, blockHash string, logs string) string {
	return fmt.Sprintf(`{"transactionHash":%q,"blockHash":%q,"blockNumber":%q,"transactionIndex":"0x2","from":%q,"to":%q,"status":"0x1","gasUsed":"0x5208","effectiveGasPrice":"0x3b9aca00","logs":%s}`,
		testTxHash, blockHash, blockHex, testWallet, testOther, logs)
}

func parentJSON(blockHex, blockHash string) string {
	return fmt.Sprintf(`{"hash":%q,"blockHash":%q,"blockNumber":%q,"transactionIndex":"0x2","from":%q,"to":%q,"value":"0x0","gasPrice":"0x3b9aca00","input":"0x"}`,
		testTxHash, blockHash, blockHex, testWallet, testOther)
}

func payloadBatch(t *testing.T, page historybackfill.Page) canonical.Batch {
	t.Helper()
	batch, ok := page.Payload.(canonical.Batch)
	if !ok {
		t.Fatalf("payload type = %T, want canonical.Batch", page.Payload)
	}
	return batch
}

func safeFailure(t *testing.T, err error) *historybackfill.SafeError {
	t.Helper()
	var safe *historybackfill.SafeError
	if !errors.As(err, &safe) {
		t.Fatalf("error %T %v is not SafeError", err, err)
	}
	return safe
}

func TestTxListUsesFrozenBoundaryAndCommitsEmptyTerminalPage(t *testing.T) {
	var listCalls atomic.Int64
	adapter, _ := testAdapter(t, StreamTxList, 1, nativeSnapshot(), func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("action") {
		case "txlist":
			listCalls.Add(1)
			if got := r.URL.Query().Get("endblock"); got != "100" {
				t.Errorf("endblock = %q, want frozen H=100", got)
			}
			if got := r.URL.Query().Get("chainid"); got != "1" {
				t.Errorf("chainid = %q", got)
			}
			if r.URL.Query().Get("page") == "1" {
				writeEnvelope(w, "["+normalRow(99)+"]")
				return
			}
			writeEnvelope(w, "[]")
		case "eth_getTransactionReceipt":
			writeProxy(w, receiptJSON("0x63", testBlock99, "[]"))
		default:
			t.Errorf("unexpected action %q", r.URL.Query().Get("action"))
			http.Error(w, "unexpected", http.StatusBadRequest)
		}
	})

	job := testJob(t, StreamTxList)
	first, err := adapter.FetchPage(context.Background(), job)
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	if first.Done {
		t.Fatal("full provider page must continue")
	}
	batch := payloadBatch(t, first)
	if batch.Status != models.ChainEventStatusObserved || batch.Finality != models.ChainFinalityProvisional {
		t.Fatalf("indexer asserted status/finality %q/%q", batch.Status, batch.Finality)
	}
	if !batch.ObservedAt.Equal(testNow) || batch.Source != models.ChainEventSourceIndexer {
		t.Fatalf("batch provenance = %+v", batch)
	}
	if len(batch.Transactions) != 1 || len(batch.Transactions[0].Events) != 2 {
		t.Fatalf("transactions/events = %+v", batch.Transactions)
	}
	transaction := batch.Transactions[0]
	if transaction.Block.ID != nil || transaction.Block.Position != 99 || transaction.Block.Hash != testBlock99 || transaction.TransactionIndex != 2 {
		t.Fatalf("transaction block identity = %+v", transaction.Block)
	}
	if transaction.RawFee == nil || *transaction.RawFee != "21000000000000" {
		t.Fatalf("raw fee = %v", transaction.RawFee)
	}
	var firstCursor cursor
	if err := json.Unmarshal(first.OpaqueCursor, &firstCursor); err != nil {
		t.Fatal(err)
	}
	if firstCursor.Page != 2 || firstCursor.Complete {
		t.Fatalf("first cursor = %+v", firstCursor)
	}

	job.OpaqueCursor = first.OpaqueCursor
	second, err := adapter.FetchPage(context.Background(), job)
	if err != nil {
		t.Fatalf("terminal page: %v", err)
	}
	if !second.Done || len(payloadBatch(t, second).Transactions) != 0 {
		t.Fatalf("empty terminal page = %+v", second)
	}
	if listCalls.Load() != 2 {
		t.Fatalf("list calls = %d, want 2", listCalls.Load())
	}
}

func TestShortPageCannotAdvanceWithoutVerifiedCoverage(t *testing.T) {
	tests := []struct {
		name     string
		rows     string
		pageSize int
	}{
		{name: "empty terminal page", rows: "[]", pageSize: 10},
		{name: "nonempty terminal page", rows: "[" + normalRow(99) + "]", pageSize: 10},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var pages []string
			adapter, _ := testAdapterWithVerifier(
				t, StreamTxList, test.pageSize, nativeSnapshot(), nil,
				func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Query().Get("action") {
					case "txlist":
						pages = append(pages, r.URL.Query().Get("page"))
						writeEnvelope(w, test.rows)
					case "eth_getTransactionReceipt":
						writeProxy(w, receiptJSON("0x63", testBlock99, "[]"))
					default:
						http.Error(w, "unexpected", http.StatusBadRequest)
					}
				},
			)
			job := testJob(t, StreamTxList)
			for attempt := 0; attempt < 2; attempt++ {
				page, err := adapter.FetchPage(context.Background(), job)
				if err == nil {
					t.Fatalf("attempt %d returned terminal page %+v", attempt+1, page)
				}
				safe := safeFailure(t, err)
				if !safe.Retryable || safe.Code != "history_evm_terminal_verifier_unconfigured" {
					t.Fatalf("attempt %d failure = %+v", attempt+1, safe)
				}
			}
			if !reflect.DeepEqual(pages, []string{"1", "1"}) {
				t.Fatalf("provider cursor advanced across failed proof: pages=%v", pages)
			}
		})
	}
}

func TestFullPageDoesNotRequireTerminalCoverageEvidence(t *testing.T) {
	adapter, _ := testAdapterWithVerifier(
		t, StreamTxList, 1, nativeSnapshot(), nil,
		func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Query().Get("action") {
			case "txlist":
				writeEnvelope(w, "["+normalRow(99)+"]")
			case "eth_getTransactionReceipt":
				writeProxy(w, receiptJSON("0x63", testBlock99, "[]"))
			default:
				http.Error(w, "unexpected", http.StatusBadRequest)
			}
		},
	)
	page, err := adapter.FetchPage(context.Background(), testJob(t, StreamTxList))
	if err != nil {
		t.Fatalf("full page: %v", err)
	}
	if page.Done {
		t.Fatal("full page completed without exhausting provider pagination")
	}
	var state cursor
	if err := json.Unmarshal(page.OpaqueCursor, &state); err != nil || state.Page != 2 {
		t.Fatalf("full-page cursor = %+v, %v", state, err)
	}
}

func TestTerminalCoverageEvidenceIsBoundToFrozenJob(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*TerminalEvidence)
		err    error
	}{
		{name: "provider below H", mutate: func(e *TerminalEvidence) { e.IndexedThrough = 99 }},
		{name: "boundary hash mismatch", mutate: func(e *TerminalEvidence) { e.BoundaryHash = testBlock99 }},
		{name: "provider mismatch", mutate: func(e *TerminalEvidence) { e.Provider = "other" }},
		{name: "chain mismatch", mutate: func(e *TerminalEvidence) { e.ChainID = 56 }},
		{name: "verifier mismatch", mutate: func(e *TerminalEvidence) { e.Verifier = "other" }},
		{name: "provider cannot verify", err: etherscan.ErrUnsupportedChain},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			verifier := &terminalVerifierStub{
				name: "test_indexed_through",
				verify: func(_ context.Context, request TerminalVerificationRequest) (TerminalEvidence, error) {
					if request.BlockchainID != testBlockchainID || request.ChainID != 1 ||
						request.Provider != ProviderEtherscanV2 || request.Stream != StreamTxList ||
						request.FrozenPosition != 100 || request.FrozenBlockHash != testBlock100 ||
						request.AllowlistRevision != 7 {
						t.Errorf("terminal request = %+v", request)
					}
					if test.err != nil {
						return TerminalEvidence{}, test.err
					}
					evidence := TerminalEvidence{
						Verifier: "test_indexed_through", Provider: request.Provider,
						ChainID: request.ChainID, IndexedThrough: request.FrozenPosition,
						BoundaryHash: request.FrozenBlockHash,
					}
					test.mutate(&evidence)
					return evidence, nil
				},
			}
			adapter, _ := testAdapterWithVerifier(
				t, StreamTxList, 10, nativeSnapshot(), verifier,
				func(w http.ResponseWriter, _ *http.Request) { writeEnvelope(w, "[]") },
			)
			page, err := adapter.FetchPage(context.Background(), testJob(t, StreamTxList))
			if err == nil {
				t.Fatalf("unverified provider completed page %+v", page)
			}
			safe := safeFailure(t, err)
			if !safe.Retryable || safe.Code != "history_evm_terminal_evidence_unavailable" {
				t.Fatalf("failure = %+v", safe)
			}
			if verifier.calls.Load() != 1 {
				t.Fatalf("verifier calls = %d", verifier.calls.Load())
			}
		})
	}
}

func TestLegacyCompleteCursorStillRequiresCoverageEvidence(t *testing.T) {
	var providerCalls atomic.Int64
	adapter, _ := testAdapterWithVerifier(
		t, StreamTxList, 10, nativeSnapshot(), nil,
		func(http.ResponseWriter, *http.Request) { providerCalls.Add(1) },
	)
	job := testJob(t, StreamTxList)
	job.OpaqueCursor = json.RawMessage(`{"version":1,"page":2,"complete":true}`)
	page, err := adapter.FetchPage(context.Background(), job)
	if err == nil || !safeFailure(t, err).Retryable {
		t.Fatalf("legacy complete cursor returned page=%+v err=%v", page, err)
	}
	if providerCalls.Load() != 0 {
		t.Fatalf("legacy complete cursor polled transaction provider %d times", providerCalls.Load())
	}
}

func TestTxListRejectsRecordsOutsideOrConflictingWithFrozenBoundary(t *testing.T) {
	t.Run("above H", func(t *testing.T) {
		var receiptCalls atomic.Int64
		adapter, _ := testAdapter(t, StreamTxList, 10, nativeSnapshot(), func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("action") == "txlist" {
				writeEnvelope(w, "["+normalRow(101)+"]")
				return
			}
			receiptCalls.Add(1)
			writeProxy(w, receiptJSON("0x65", testBlock99, "[]"))
		})
		_, err := adapter.FetchPage(context.Background(), testJob(t, StreamTxList))
		if err == nil || safeFailure(t, err).Retryable {
			t.Fatalf("outside-H error = %v", err)
		}
		if receiptCalls.Load() != 0 {
			t.Fatalf("receipt fetched for row above H")
		}
	})

	t.Run("H hash mismatch", func(t *testing.T) {
		adapter, _ := testAdapter(t, StreamTxList, 10, nativeSnapshot(), func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Query().Get("action") {
			case "txlist":
				writeEnvelope(w, "["+normalRow(100)+"]")
			case "eth_getTransactionReceipt":
				writeProxy(w, receiptJSON("0x64", testBlock99, "[]"))
			}
		})
		_, err := adapter.FetchPage(context.Background(), testJob(t, StreamTxList))
		if err == nil || safeFailure(t, err).Retryable {
			t.Fatalf("boundary hash error = %v", err)
		}
	})
}

func TestProviderFailureClassificationIsRedactedAndDeterministic(t *testing.T) {
	tests := []struct {
		name      string
		handler   http.HandlerFunc
		retryable bool
	}{
		{
			name: "503 transient", retryable: true,
			handler: func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "private upstream body", http.StatusServiceUnavailable)
			},
		},
		{
			name: "malformed permanent", retryable: false,
			handler: func(w http.ResponseWriter, _ *http.Request) { writeEnvelope(w, `{}`) },
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			adapter, _ := testAdapter(t, StreamTxList, 10, nativeSnapshot(), test.handler)
			_, err := adapter.FetchPage(context.Background(), testJob(t, StreamTxList))
			if err == nil {
				t.Fatal("expected failure")
			}
			safe := safeFailure(t, err)
			if safe.Retryable != test.retryable {
				t.Fatalf("retryable = %v, want %v (%v)", safe.Retryable, test.retryable, err)
			}
			if strings.Contains(safe.PublicMessage, "private") || strings.Contains(safe.Code, "private") {
				t.Fatalf("public failure leaked provider body: %+v", safe)
			}
		})
	}
}

func TestInternalStreamRequiresProxyAndReceiptIdentity(t *testing.T) {
	adapter, _ := testAdapter(t, StreamTxListInternal, 10, nativeSnapshot(), func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("action") {
		case "txlistinternal":
			if r.URL.Query().Get("endblock") != "100" {
				t.Errorf("internal endblock = %q", r.URL.Query().Get("endblock"))
			}
			writeEnvelope(w, fmt.Sprintf(`[{"blockNumber":"99","timeStamp":"1700000000","hash":%q,"from":%q,"to":%q,"value":"1000","traceId":"0_1","type":"call","isError":"0"}]`,
				testTxHash, testTraceFrom, testWallet))
		case "eth_getTransactionByHash":
			writeProxy(w, parentJSON("0x63", testBlock99))
		case "eth_getTransactionReceipt":
			writeProxy(w, receiptJSON("0x63", testBlock99, "[]"))
		default:
			http.Error(w, "unexpected", http.StatusBadRequest)
		}
	})

	page, err := adapter.FetchPage(context.Background(), testJob(t, StreamTxListInternal))
	if err != nil {
		t.Fatalf("fetch internal: %v", err)
	}
	if !page.Done {
		t.Fatal("short internal page must finish")
	}
	batch := payloadBatch(t, page)
	if len(batch.Transactions) != 1 || len(batch.Transactions[0].Events) != 1 {
		t.Fatalf("internal batch = %+v", batch.Transactions)
	}
	transaction := batch.Transactions[0]
	if transaction.RawFee == nil || *transaction.RawFee != "21000000000000" ||
		transaction.Fee == nil || transaction.Fee.String() != "0.000021" {
		t.Fatalf("internal parent fee = %v/%v", transaction.Fee, transaction.RawFee)
	}
	event := transaction.Events[0]
	wantKey := "evm:" + testTxHash + ":native:trace:0_1"
	if event.EventKey != wantKey || event.ObservationKey != StreamTxListInternal+":"+wantKey {
		t.Fatalf("internal identity = %+v", event)
	}
	if len(event.Effects) != 2 || event.Effects[1].RawAmount != "1000" {
		t.Fatalf("internal effects = %+v", event.Effects)
	}
}

func TestTokenStreamUsesProvenLogIndexAndReplaysDeterministically(t *testing.T) {
	fromTopic := addressTopic(testWallet)
	toTopic := addressTopic(testOther)
	data := uint256Word(1_250_000)
	receiptLog := fmt.Sprintf(`{"address":%q,"topics":[%q,%q,%q],"data":%q,"blockNumber":"0x63","blockHash":%q,"logIndex":"0x5","transactionHash":%q,"transactionIndex":"0x2","removed":false}`,
		testContract, chainevm.ERC20TransferTopic, fromTopic, toTopic, data, testBlock99, testTxHash)
	var getLogsCalls atomic.Int64
	adapter, _ := testAdapter(t, StreamTokenTx, 10, tokenSnapshot(), func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("action") {
		case "getLogs":
			getLogsCalls.Add(1)
			q := r.URL.Query()
			if q.Get("module") != "logs" || q.Get("toBlock") != "100" || q.Get("topic1") != fromTopic || q.Get("topic2") != "" {
				t.Errorf("unsafe token-log query: %v", q)
			}
			writeEnvelope(w, fmt.Sprintf(`[{"address":%q,"topics":[%q,%q,%q],"data":%q,"blockNumber":"0x63","blockHash":%q,"timeStamp":"0x6553f100","logIndex":"0x5","transactionHash":%q,"transactionIndex":"0x2"}]`,
				testContract, chainevm.ERC20TransferTopic, fromTopic, toTopic, data, testBlock99, testTxHash))
		case "eth_getTransactionByHash":
			writeProxy(w, parentJSON("0x63", testBlock99))
		case "eth_getTransactionReceipt":
			writeProxy(w, receiptJSON("0x63", testBlock99, "["+receiptLog+"]"))
		default:
			t.Errorf("unexpected token action %q", r.URL.Query().Get("action"))
			http.Error(w, "unexpected", http.StatusBadRequest)
		}
	})

	job := testJob(t, StreamTokenTx)
	first, err := adapter.FetchPage(context.Background(), job)
	if err != nil {
		t.Fatalf("fetch token: %v", err)
	}
	if first.Done {
		t.Fatal("outgoing short page must advance to incoming direction")
	}
	batch := payloadBatch(t, first)
	if len(batch.Transactions) != 1 || len(batch.Transactions[0].Events) != 1 {
		t.Fatalf("token batch = %+v", batch.Transactions)
	}
	transaction := batch.Transactions[0]
	if transaction.RawFee == nil || *transaction.RawFee != "21000000000000" ||
		transaction.Fee == nil || transaction.Fee.String() != "0.000021" {
		t.Fatalf("token parent fee = %v/%v", transaction.Fee, transaction.RawFee)
	}
	event := transaction.Events[0]
	wantKey := "evm:" + testTxHash + ":erc20:" + testContract + ":5"
	if event.EventKey != wantKey || event.Effects[1].RawAmount != "1250000" || event.Effects[1].ChainAssetID != testTokenID {
		t.Fatalf("token event = %+v", event)
	}
	var state cursor
	if err := json.Unmarshal(first.OpaqueCursor, &state); err != nil {
		t.Fatal(err)
	}
	if state.Direction != "incoming" || state.Page != 1 || state.AssetIndex != 0 {
		t.Fatalf("token continuation = %+v", state)
	}

	replay, err := adapter.FetchPage(context.Background(), job)
	if err != nil {
		t.Fatalf("replay token page: %v", err)
	}
	if !reflect.DeepEqual(first, replay) {
		t.Fatalf("same cursor replay changed payload\nfirst=%+v\nreplay=%+v", first, replay)
	}
	if getLogsCalls.Load() != 2 {
		t.Fatalf("getLogs calls = %d, want 2", getLogsCalls.Load())
	}
}

func TestImmutableAllowlistRevisionFailsBeforeProviderCall(t *testing.T) {
	var providerCalls atomic.Int64
	snapshot := tokenSnapshot()
	snapshot.Revision++
	adapter, loader := testAdapter(t, StreamTokenTx, 10, snapshot, func(http.ResponseWriter, *http.Request) {
		providerCalls.Add(1)
	})
	_, err := adapter.FetchPage(context.Background(), testJob(t, StreamTokenTx))
	if err == nil || safeFailure(t, err).Retryable {
		t.Fatalf("revision mismatch error = %v", err)
	}
	if loader.calls.Load() != 1 || providerCalls.Load() != 0 {
		t.Fatalf("loader/provider calls = %d/%d", loader.calls.Load(), providerCalls.Load())
	}
}

func TestMalformedCursorIsPermanentAndDoesNotPollProvider(t *testing.T) {
	var calls atomic.Int64
	adapter, _ := testAdapter(t, StreamTxList, 10, nativeSnapshot(), func(http.ResponseWriter, *http.Request) {
		calls.Add(1)
	})
	job := testJob(t, StreamTxList)
	job.OpaqueCursor = json.RawMessage(`{"version":1,"page":1,"direction":"incoming"}`)
	_, err := adapter.FetchPage(context.Background(), job)
	if err == nil || safeFailure(t, err).Retryable {
		t.Fatalf("cursor error = %v", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("provider called for malformed cursor")
	}
}

func addressTopic(address string) string {
	return "0x" + strings.Repeat("0", 24) + strings.TrimPrefix(address, "0x")
}

func uint256Word(value uint64) string {
	return "0x" + fmt.Sprintf("%064x", value)
}

func TestConfigUsesPostJuly2026EtherscanPageCap(t *testing.T) {
	_, err := Config{PageSize: 1001}.withDefaults()
	if err == nil {
		t.Fatal("page size above current Etherscan cap was accepted")
	}
	config, err := (Config{}).withDefaults()
	if err != nil || config.PageSize != defaultPageSize || strconv.Itoa(maximumPageSize) != "1000" {
		t.Fatalf("config defaults = %+v, %v", config, err)
	}
}

func TestDefaultAdaptersExcludeIndexerOnlyInternalTransfers(t *testing.T) {
	client := etherscan.NewClient("http://unused.invalid", "", 0, nil)
	loader := &staticAssetLoader{snapshot: nativeSnapshot()}
	adapters, err := NewAdapters(testBlockchainID, 1, client, loader, Config{})
	if err != nil {
		t.Fatalf("new default adapters: %v", err)
	}
	var streams []string
	for _, adapter := range adapters {
		streams = append(streams, adapter.Key().Stream)
	}
	if !reflect.DeepEqual(streams, []string{StreamTxList, StreamTokenTx}) {
		t.Fatalf("default streams = %v", streams)
	}

	adapters, err = NewAdapters(
		testBlockchainID, 1, client, loader, Config{EnableInternalTransfers: true},
	)
	if err != nil {
		t.Fatalf("new trace-capable adapters: %v", err)
	}
	streams = streams[:0]
	for _, adapter := range adapters {
		streams = append(streams, adapter.Key().Stream)
	}
	if !reflect.DeepEqual(streams, []string{StreamTxList, StreamTxListInternal, StreamTokenTx}) {
		t.Fatalf("trace-capable streams = %v", streams)
	}
}
