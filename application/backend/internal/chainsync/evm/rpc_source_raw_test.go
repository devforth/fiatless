package evm

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/google/uuid"

	"github.com/devforth/fiatless/application/backend/internal/httpclient"
)

func fixtureJSON(t *testing.T, name string) json.RawMessage {
	t.Helper()
	file, err := os.Open(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	reader, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

type fakeRPCError struct {
	code    int
	message string
}

func (e *fakeRPCError) Error() string  { return e.message }
func (e *fakeRPCError) ErrorCode() int { return e.code }

// How geth, bor and erigon refuse a method they lack.
func methodMissing(method string) error {
	return &fakeRPCError{code: -32601, message: "the method " + method + " does not exist/is not available"}
}

// Results are keyed "method firstArg"; a method with no result answers as missing, like geth.
type rawFakeRPC struct {
	*fakeRPC
	mu      sync.Mutex
	results map[string]json.RawMessage
	errs    map[string]error
	calls   []string
}

func newRawFakeRPC(inner *fakeRPC) *rawFakeRPC {
	return &rawFakeRPC{fakeRPC: inner, results: map[string]json.RawMessage{}, errs: map[string]error{}}
}

func (r *rawFakeRPC) CallContext(ctx context.Context, result any, method string, args ...any) error {
	key := method
	if len(args) > 0 {
		key = method + " " + fmt.Sprint(args[0])
	}
	r.mu.Lock()
	r.calls = append(r.calls, key)
	err, payload := r.errs[key], r.results[key]
	r.mu.Unlock()
	if err != nil {
		return err
	}
	if payload == nil && method == "eth_getTransactionReceipt" && len(args) == 1 {
		// Unset receipts answer from the typed fixture, as a node serves both from one store.
		receipt, receiptErr := r.fakeRPC.TransactionReceipt(ctx, args[0].(common.Hash))
		if receiptErr != nil {
			return receiptErr
		}
		if payload, err = json.Marshal(receipt); err != nil {
			return err
		}
	}
	if payload == nil {
		return methodMissing(method)
	}
	return json.Unmarshal(payload, result)
}

func (r *rawFakeRPC) count(method string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, call := range r.calls {
		if call == method || strings.HasPrefix(call, method+" ") {
			n++
		}
	}
	return n
}

func (r *rawFakeRPC) set(t *testing.T, key string, value any) {
	t.Helper()
	payload, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	r.results[key] = payload
	r.mu.Unlock()
}

func rawFixtureRPC(t *testing.T, f rpcSourceFixture) *rawFakeRPC {
	t.Helper()
	headerJSON, err := json.Marshal(f.header)
	if err != nil {
		t.Fatal(err)
	}
	var block map[string]any
	if err := json.Unmarshal(headerJSON, &block); err != nil {
		t.Fatal(err)
	}
	block["hash"] = f.block.Hash()
	block["transactions"] = []any{map[string]any{
		"hash": f.tx.Hash(), "from": f.from, "to": f.tx.To(), "nonce": hexutil.Uint64(f.tx.Nonce()),
		"value": (*hexutil.Big)(f.tx.Value()),
		"input": hexutil.Bytes(f.tx.Data()), "type": hexutil.Uint64(f.tx.Type()),
		"gasPrice": (*hexutil.Big)(f.tx.GasPrice()), "chainId": (*hexutil.Big)(f.tx.ChainId()),
		"blockHash": f.block.Hash(), "blockNumber": (*hexutil.Big)(f.block.Number()), "transactionIndex": hexutil.Uint64(0),
	}}
	block["uncles"] = []any{}
	rpc := newRawFakeRPC(f.rpc)
	rpc.set(t, "eth_getBlockByNumber 0x32", block)
	rpc.set(t, "eth_getBlockReceipts "+f.block.Hash().Hex(), []*types.Receipt{f.receipt})
	return rpc
}

func sourceWith(t *testing.T, rpc RPC, chainID *big.Int, logger *slog.Logger) *RPCSource {
	t.Helper()
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	source, err := NewRPCSource(rpc, RPCSourceConfig{ChainID: chainID, Logger: logger})
	if err != nil {
		t.Fatal(err)
	}
	return source
}

type recordingHandler struct {
	mu      sync.Mutex
	records []slog.Record
}

func (h *recordingHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *recordingHandler) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h *recordingHandler) WithGroup(string) slog.Handler            { return h }
func (h *recordingHandler) Handle(_ context.Context, record slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.records = append(h.records, record)
	return nil
}

func (h *recordingHandler) count(level slog.Level, substring string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, record := range h.records {
		if record.Level == level && strings.Contains(record.Message, substring) {
			n++
		}
	}
	return n
}

func recordingLogger() (*slog.Logger, *recordingHandler) {
	handler := &recordingHandler{}
	return slog.New(handler), handler
}

func TestRawBlockWalkEqualsTypedBlockWalkAndByHash(t *testing.T) {
	fixture := newRPCSourceFixture(t)
	typed := fixture.source(t)
	typedEnvelope, err := typed.Block(context.Background(), 50)
	if err != nil {
		t.Fatal(err)
	}
	evidence, err := typed.TransactionByHash(context.Background(), strings.ToLower(fixture.tx.Hash().Hex()))
	if err != nil {
		t.Fatal(err)
	}

	rpc := rawFixtureRPC(t, fixture)
	receiptsBefore := fixture.rpc.receiptCalls.Load()
	rawEnvelope, err := sourceWith(t, rpc, fixture.chainID, nil).Block(context.Background(), 50)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(rawEnvelope, typedEnvelope) {
		t.Fatalf("raw block walk differs from the typed one:\n raw:   %#v\n typed: %#v", rawEnvelope, typedEnvelope)
	}
	if !reflect.DeepEqual(rawEnvelope.Observations[0], evidence.Observation) {
		t.Fatalf("raw block walk differs from the by-hash read:\n raw:     %#v\n by hash: %#v", rawEnvelope.Observations[0], evidence.Observation)
	}
	if rpc.count("eth_getBlockByNumber") != 1 || rpc.count("eth_getBlockReceipts") != 1 ||
		fixture.rpc.receiptCalls.Load() != receiptsBefore {
		t.Fatalf("raw walk calls = %v, per-transaction receipts = %d; want one block, one receipts call, no receipt one at a time",
			rpc.calls, fixture.rpc.receiptCalls.Load()-receiptsBefore)
	}
}

func TestBlockReceiptsFallBackPerTransactionOnlyWhenTheMethodIsMissing(t *testing.T) {
	t.Run("a missing method is remembered and announced once", func(t *testing.T) {
		fixture := newRPCSourceFixture(t)
		rpc := rawFixtureRPC(t, fixture)
		rpc.errs["eth_getBlockReceipts "+fixture.block.Hash().Hex()] = methodMissing("eth_getBlockReceipts")
		logger, records := recordingLogger()
		source := sourceWith(t, rpc, fixture.chainID, logger)
		for i := range 2 {
			envelope, err := source.Block(context.Background(), 50)
			if err != nil {
				t.Fatalf("block %d: %v", i, err)
			}
			if len(envelope.Observations) != 1 || envelope.Observations[0].FeeAtomic != "410000" {
				t.Fatalf("block %d: %#v", i, envelope.Observations)
			}
		}
		if rpc.count("eth_getBlockReceipts") != 1 {
			t.Fatalf("eth_getBlockReceipts was called %d times, want once: the missing method must be remembered", rpc.count("eth_getBlockReceipts"))
		}
		if fixture.rpc.receiptCalls.Load() != 2 {
			t.Fatalf("per-transaction receipts = %d, want 2 (one per block)", fixture.rpc.receiptCalls.Load())
		}
		if records.count(slog.LevelWarn, "eth_getBlockReceipts") != 1 {
			t.Fatalf("notices = %d, want exactly one", records.count(slog.LevelWarn, "eth_getBlockReceipts"))
		}
	})

	t.Run("a refusal that names no method falls back for that block only", func(t *testing.T) {
		fixture := newRPCSourceFixture(t)
		rpc := rawFixtureRPC(t, fixture)
		key := "eth_getBlockReceipts " + fixture.block.Hash().Hex()
		rpc.errs[key] = &restrictedStatus{code: http.StatusForbidden}
		logger, records := recordingLogger()
		source := sourceWith(t, rpc, fixture.chainID, logger)
		if _, err := source.Block(context.Background(), 50); err != nil {
			t.Fatalf("refused block: %v", err)
		}
		delete(rpc.errs, key)
		if _, err := source.Block(context.Background(), 50); err != nil {
			t.Fatal(err)
		}
		if rpc.count("eth_getBlockReceipts") != 2 || fixture.rpc.receiptCalls.Load() != 1 ||
			records.count(slog.LevelWarn, "eth_getBlockReceipts") != 0 {
			t.Fatalf("eth_getBlockReceipts calls = %d, per-transaction receipts = %d, notices = %d; want 2, 1, 0: a refusal must not switch the method off",
				rpc.count("eth_getBlockReceipts"), fixture.rpc.receiptCalls.Load(), records.count(slog.LevelWarn, "eth_getBlockReceipts"))
		}
	})

	t.Run("a failing method is an error and is tried again", func(t *testing.T) {
		fixture := newRPCSourceFixture(t)
		rpc := rawFixtureRPC(t, fixture)
		rpc.errs["eth_getBlockReceipts "+fixture.block.Hash().Hex()] = errors.New("502 bad gateway")
		source := sourceWith(t, rpc, fixture.chainID, nil)
		_, err := source.Block(context.Background(), 50)
		if err == nil || !strings.Contains(err.Error(), "eth_getBlockReceipts") || !strings.Contains(err.Error(), "502") {
			t.Fatalf("error = %v, want the failing eth_getBlockReceipts call", err)
		}
		delete(rpc.errs, "eth_getBlockReceipts "+fixture.block.Hash().Hex())
		if _, err := source.Block(context.Background(), 50); err != nil {
			t.Fatal(err)
		}
		if rpc.count("eth_getBlockReceipts") != 2 || fixture.rpc.receiptCalls.Load() != 0 {
			t.Fatalf("eth_getBlockReceipts calls = %d, per-transaction receipts = %d; a failure must not switch the method off",
				rpc.count("eth_getBlockReceipts"), fixture.rpc.receiptCalls.Load())
		}
	})

	t.Run("receipts must be the block's, in order", func(t *testing.T) {
		fixture := newRPCSourceFixture(t)
		rpc := rawFixtureRPC(t, fixture)
		source := sourceWith(t, rpc, fixture.chainID, nil)

		rpc.set(t, "eth_getBlockReceipts "+fixture.block.Hash().Hex(), []*types.Receipt{})
		_, err := source.Block(context.Background(), 50)
		if err == nil || !strings.Contains(err.Error(), "returned 0 receipts for 1 transactions") {
			t.Fatalf("short receipt list error = %v", err)
		}

		other := *fixture.receipt
		other.TxHash = common.HexToHash("0xbeef")
		rpc.set(t, "eth_getBlockReceipts "+fixture.block.Hash().Hex(), []*types.Receipt{&other})
		_, err = source.Block(context.Background(), 50)
		if err == nil || !strings.Contains(err.Error(), "receipt 0 is for transaction") {
			t.Fatalf("foreign receipt error = %v", err)
		}
		if fixture.rpc.receiptCalls.Load() != 0 {
			t.Fatalf("a wrong answer fell back to per-transaction receipts (%d calls); it is a broken node, not a missing method", fixture.rpc.receiptCalls.Load())
		}
	})
}

func TestRawBlockRefusesWhatItCannotProve(t *testing.T) {
	tests := []struct {
		name    string
		arrange func(t *testing.T, rpc *rawFakeRPC, block map[string]any)
		want    string
	}{
		{
			name: "a hash its header did not produce",
			arrange: func(_ *testing.T, _ *rawFakeRPC, block map[string]any) {
				block["hash"] = common.HexToHash("0xbad")
			},
			want: "differs from the hash of its header",
		},
		{
			name: "a transaction that names another block",
			arrange: func(_ *testing.T, _ *rawFakeRPC, block map[string]any) {
				block["transactions"].([]any)[0].(map[string]any)["blockHash"] = common.HexToHash("0xbad")
			},
			want: "names block",
		},
		{
			name: "a transaction out of position",
			arrange: func(_ *testing.T, _ *rawFakeRPC, block map[string]any) {
				block["transactions"].([]any)[0].(map[string]any)["transactionIndex"] = hexutil.Uint64(3)
			},
			want: "reports index 3 at position 0",
		},
		{
			name: "no block at the position",
			arrange: func(_ *testing.T, rpc *rawFakeRPC, _ map[string]any) {
				rpc.results["eth_getBlockByNumber 0x32"] = json.RawMessage("null")
			},
			want: "node has no block at this position",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := newRPCSourceFixture(t)
			rpc := rawFixtureRPC(t, fixture)
			var block map[string]any
			if err := json.Unmarshal(rpc.results["eth_getBlockByNumber 0x32"], &block); err != nil {
				t.Fatal(err)
			}
			test.arrange(t, rpc, block)
			if test.want != "node has no block at this position" {
				rpc.set(t, "eth_getBlockByNumber 0x32", block)
			}
			_, err := sourceWith(t, rpc, fixture.chainID, nil).Block(context.Background(), 50)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want %q", err, test.want)
			}
		})
	}
}

type poolRPC struct {
	inFlight    atomic.Int32
	maxInFlight atomic.Int32
	calls       atomic.Int32
	fail        common.Hash
}

func (p *poolRPC) BlockNumber(context.Context) (uint64, error) { return 0, nil }
func (p *poolRPC) HeaderByNumber(context.Context, *big.Int) (*types.Header, error) {
	return nil, errors.New("unused")
}
func (p *poolRPC) BlockByNumber(context.Context, *big.Int) (*types.Block, error) {
	return nil, errors.New("unused")
}
func (p *poolRPC) TransactionReceipt(_ context.Context, hash common.Hash) (*types.Receipt, error) {
	p.calls.Add(1)
	current := p.inFlight.Add(1)
	defer p.inFlight.Add(-1)
	for {
		seen := p.maxInFlight.Load()
		if current <= seen || p.maxInFlight.CompareAndSwap(seen, current) {
			break
		}
	}
	time.Sleep(5 * time.Millisecond)
	if hash == p.fail {
		return nil, errors.New("node refused")
	}
	return &types.Receipt{TxHash: hash}, nil
}

func TestReceiptsOneByOneKeepOrderAndRunConcurrently(t *testing.T) {
	transactions := make([]nodeTransaction, 40)
	for index := range transactions {
		transactions[index] = nodeTransaction{Hash: common.BigToHash(big.NewInt(int64(index + 1)))}
	}
	rpc := &poolRPC{}
	receipts, _, err := sourceWith(t, rpc, big.NewInt(1), nil).receiptsOneByOne(context.Background(), transactions)
	if err != nil {
		t.Fatal(err)
	}
	for index, receipt := range receipts {
		if receipt == nil || receipt.TxHash != transactions[index].Hash {
			t.Fatalf("receipt %d = %#v, want the receipt of transaction %d", index, receipt, index)
		}
	}
	if peak := rpc.maxInFlight.Load(); peak > receiptWorkers || peak < 2 {
		t.Fatalf("peak in-flight receipts = %d, want between 2 and %d", peak, receiptWorkers)
	}

	failing := &poolRPC{fail: transactions[3].Hash}
	_, _, err = sourceWith(t, failing, big.NewInt(1), nil).receiptsOneByOne(context.Background(), transactions)
	if err == nil || !strings.Contains(err.Error(), "transaction 3 receipt") || !strings.Contains(err.Error(), "node refused") {
		t.Fatalf("error = %v, want transaction 3's refusal", err)
	}
	if failing.calls.Load() >= int32(len(transactions)) {
		t.Fatalf("all %d receipts were read after the first failure; the rest must be cancelled", failing.calls.Load())
	}
}

type restrictedStatus struct{ code int }

func (e *restrictedStatus) Error() string {
	return "ethereum restricted RPC returned a non-success HTTP status"
}
func (e *restrictedStatus) HTTPStatusCode() int { return e.code }

// Only answerMissing may switch a capability off for good.
func TestAnswerOfTellsAMissingMethodFromARefusalAndAFailure(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want methodAnswer
	}{
		{"geth: method does not exist", methodMissing("trace_block"), answerMissing},
		{"-32601 that names no method", &fakeRPCError{code: -32601, message: "Method not found"}, answerMissing},
		{"1rpc: method not allowed", &fakeRPCError{code: -32600, message: "Method trace_block not allowed"}, answerMissing},
		{"wrapped", fmt.Errorf("trace_block: %w", methodMissing("trace_block")), answerMissing},
		{"another method not allowed", &fakeRPCError{code: -32600, message: "Method debug_traceBlockByNumber not allowed"}, answerRefused},
		{"upstream not available", &fakeRPCError{code: -32000, message: "upstream service not available, try again"}, answerRefused},
		{"node error", &fakeRPCError{code: -32000, message: "execution timeout"}, answerFailed},
		{"pruned state", fmt.Errorf("trace_block: %w", prunedStateAnswers[1]), answerFailed},
		{"http 403", gethrpc.HTTPError{StatusCode: http.StatusForbidden}, answerRefused},
		{"http 404", gethrpc.HTTPError{StatusCode: http.StatusNotFound}, answerRefused},
		{"http 405", gethrpc.HTTPError{StatusCode: http.StatusMethodNotAllowed}, answerRefused},
		{"http 501", gethrpc.HTTPError{StatusCode: http.StatusNotImplemented}, answerRefused},
		{"http 403 whose body names the method", gethrpc.HTTPError{
			StatusCode: http.StatusForbidden, Body: []byte(`{"message":"Method trace_block not allowed"}`),
		}, answerRefused},
		{"http 429", gethrpc.HTTPError{StatusCode: http.StatusTooManyRequests}, answerFailed},
		{"http 500", gethrpc.HTTPError{StatusCode: http.StatusInternalServerError}, answerFailed},
		{"drpc: http 400 not available on free plan", gethrpc.HTTPError{
			StatusCode: http.StatusBadRequest, Body: []byte(`{"message":"method is not available on free plan, please upgrade to paid plan","code":35}`),
		}, answerRefused},
		{"http 400 naming the method", gethrpc.HTTPError{
			StatusCode: http.StatusBadRequest, Body: []byte(`{"message":"Unsupported method: trace_block"}`),
		}, answerMissing},
		{"http 400 otherwise", gethrpc.HTTPError{StatusCode: http.StatusBadRequest, Body: []byte("bad json")}, answerFailed},
		{"restricted transport 403", &restrictedStatus{code: http.StatusForbidden}, answerRefused},
		{"restricted transport 401", &restrictedStatus{code: http.StatusUnauthorized}, answerFailed},
		{"zan.top: string result", &resultMessageError{message: `cu limit exceeded; Method "trace_block" is not available for unregistered accounts.`}, answerMissing},
		{"string result that names no method", &resultMessageError{message: "Method not supported"}, answerRefused},
		{"timeout", context.DeadlineExceeded, answerFailed},
		{"nil", nil, answerFailed},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := answerOf(test.err, "trace_block"); got != test.want {
				t.Fatalf("answerOf(%v) = %d, want %d", test.err, got, test.want)
			}
		})
	}
}

func TestHeadsAreReusedWithinTheMemoWindow(t *testing.T) {
	if _, err := NewRPCSource(newRPCSourceFixture(t).rpc, RPCSourceConfig{
		ChainID: big.NewInt(1337), HeadsMemoWindow: MaximumHeadsMemoWindow + time.Nanosecond,
	}); err == nil || !strings.Contains(err.Error(), "heads memo window") {
		t.Fatalf("window over the maximum: err = %v", err)
	}
	unmemoised := newRPCSourceFixture(t)
	for range 2 {
		if _, err := unmemoised.source(t).Heads(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if unmemoised.rpc.latestHeaderCalls.Load() != 2 {
		t.Fatalf("without a window the node was read %d times, want every time", unmemoised.rpc.latestHeaderCalls.Load())
	}

	fixture := newRPCSourceFixture(t)
	now := time.Date(2026, 9, 3, 9, 0, 0, 0, time.UTC)
	source, err := NewRPCSource(fixture.rpc, RPCSourceConfig{
		ChainID: fixture.chainID, HeadsMemoWindow: DefaultHeadsMemoWindow, Clock: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	first, err := source.Heads(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if first.Observed.Position != 50 || !first.ObservedAt.Equal(now) {
		t.Fatalf("first heads = %#v", first)
	}

	fixture.rpc.blockNumber = 51
	now = now.Add(DefaultHeadsMemoWindow)
	again, err := source.Heads(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if again.Observed.Position != 50 || fixture.rpc.latestHeaderCalls.Load() != 1 {
		t.Fatalf("within the window: position %d after %d node reads, want 50 after 1", again.Observed.Position, fixture.rpc.latestHeaderCalls.Load())
	}

	now = now.Add(time.Nanosecond)
	if _, err := source.Heads(context.Background()); err == nil || fixture.rpc.latestHeaderCalls.Load() != 2 {
		t.Fatalf("past the window with no header 51: err = %v after %d node reads", err, fixture.rpc.latestHeaderCalls.Load())
	}
	fixture.rpc.headers["51"] = &types.Header{ParentHash: fixture.header.Hash(), Number: big.NewInt(51), Difficulty: new(big.Int), GasLimit: 30_000_000, Time: fixture.header.Time + 1}
	fresh, err := source.Heads(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if fresh.Observed.Position != 51 || fixture.rpc.latestHeaderCalls.Load() != 3 {
		t.Fatalf("past the window: position %d after %d node reads, want 51 after 3", fresh.Observed.Position, fixture.rpc.latestHeaderCalls.Load())
	}

	now = now.Add(-2 * time.Second)
	if _, err := source.Heads(context.Background()); err != nil || fixture.rpc.latestHeaderCalls.Load() != 4 {
		t.Fatalf("clock moved back: err = %v after %d node reads, want a fresh read (4)", err, fixture.rpc.latestHeaderCalls.Load())
	}
}

// Polygon block 93117280 and its receipts as bor served them, gzipped unmodified under testdata.
func polygonStateSyncRPC(t *testing.T) *rawFakeRPC {
	t.Helper()
	rpc := newRawFakeRPC(&fakeRPC{})
	rpc.results["eth_getBlockByNumber 0x58cdb60"] = fixtureJSON(t, "polygon_93117280_block.json.gz")
	rpc.results["eth_getBlockReceipts "+polygonStateSyncBlockHash] = fixtureJSON(t, "polygon_93117280_receipts.json.gz")
	return rpc
}

const (
	polygonStateSyncBlock     = uint64(93117280)
	polygonStateSyncBlockHash = "0xc6f298a414275d3bfcf5f43c2dae9bc25315573f8621910304640036789b191d"
	polygonStateSyncTx        = "0x4ccf03e35da018b296d8c4eff5a44fbbd1a7c3cb896b309feaf5af18cfb35ee7"
	zeroAddress               = "0x0000000000000000000000000000000000000000"
)

func TestBlockReadsBorStateSyncBlockRawWhereTypedDecodingRefuses(t *testing.T) {
	rpc := polygonStateSyncRPC(t)
	var body struct {
		Transactions []json.RawMessage `json:"transactions"`
	}
	if err := json.Unmarshal(rpc.results["eth_getBlockByNumber 0x58cdb60"], &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Transactions) != 55 {
		t.Fatalf("fixture holds %d transactions, want 55", len(body.Transactions))
	}
	// Anti-vacuity: go-ethereum's typed decoding really refuses it.
	if err := new(types.Transaction).UnmarshalJSON(body.Transactions[54]); !errors.Is(err, types.ErrTxTypeNotSupported) {
		t.Fatalf("go-ethereum decoding of the state-sync transaction = %v, want ErrTxTypeNotSupported", err)
	}

	envelope, err := sourceWith(t, rpc, big.NewInt(137), nil).Block(context.Background(), polygonStateSyncBlock)
	if err != nil {
		t.Fatal(err)
	}
	if envelope.Hash != polygonStateSyncBlockHash || len(envelope.Observations) != 55 {
		t.Fatalf("block = %s with %d observations", envelope.Hash, len(envelope.Observations))
	}
	stateSync := envelope.Observations[54]
	if stateSync.TxHash != polygonStateSyncTx || stateSync.TransactionIndex != 54 || stateSync.From != zeroAddress ||
		stateSync.To == nil || *stateSync.To != zeroAddress || stateSync.ValueAtomic != "0" || stateSync.FeeAtomic != "0" ||
		stateSync.Input != "0x" || !stateSync.Succeeded || len(stateSync.Logs) != 2 || stateSync.Logs[0].LogIndex != 594 {
		t.Fatalf("state-sync observation = %#v", stateSync)
	}

	// Tx 13 reverted yet carries bor's LogFeeTransfer log: dropped, while its fee stays.
	reverted := envelope.Observations[13]
	if reverted.Succeeded || len(reverted.Logs) != 0 || reverted.FeeAtomic == "0" {
		t.Fatalf("reverted observation = %#v", reverted)
	}

	const usdce, depositor = "0x2791bca1f2de4661ed88a30c99a7a9449aa84174", "0x89dab6864dec6819c81e68bf692cb8498758ddd0"
	tokenID := uuid.New()
	decoder := mustDecoder(t, Asset{ChainAssetID: uuid.New(), Decimals: 18}, map[string]Asset{usdce: {ChainAssetID: tokenID, Decimals: 6}})
	decoded, err := decoder.Decode(stateSync)
	if err != nil {
		t.Fatal(err)
	}
	if len(decoded.Events) != 1 || decoded.Events[0].LogIndex == nil || *decoded.Events[0].LogIndex != 594 {
		t.Fatalf("events = %#v, want the USDC.e mint alone", decoded.Events)
	}
	assertTransferEffects(t, decoded.Events[0].Effects, tokenID, zeroAddress, depositor, "-19163541", "19163541", "-19.163541", "19.163541")

	for index, observation := range envelope.Observations {
		if _, err := decoder.Decode(observation); err != nil {
			t.Fatalf("transaction %d: %v", index, err)
		}
	}
	if rpc.count("eth_getBlockByNumber") != 1 || rpc.count("eth_getBlockReceipts") != 1 || rpc.fakeRPC.receiptCalls.Load() != 0 {
		t.Fatalf("calls = %v, per-transaction receipts = %d", rpc.calls, rpc.fakeRPC.receiptCalls.Load())
	}
}

func TestBlockReceiptsAreRequestedByTheDecodedBlocksHash(t *testing.T) {
	fixture := newRPCSourceFixture(t)
	rpc := rawFixtureRPC(t, fixture)
	source := sourceWith(t, rpc, fixture.chainID, nil)

	// By number the provider answers another fork's receipts; by the block's own hash, the block's.
	foreign := *fixture.receipt
	foreign.TxHash = common.HexToHash("0xbeef")
	rpc.set(t, "eth_getBlockReceipts 0x32", []*types.Receipt{&foreign, &foreign})
	rpc.set(t, "eth_getBlockReceipts "+fixture.block.Hash().Hex(), []*types.Receipt{fixture.receipt})

	envelope, err := source.Block(context.Background(), 50)
	if err != nil {
		t.Fatalf("Block() paired the block with receipts fetched by number: %v", err)
	}
	if len(envelope.Observations) != 1 || envelope.Observations[0].FeeAtomic != "410000" {
		t.Fatalf("observations = %#v, want the block's own receipt applied", envelope.Observations)
	}
	if rpc.count("eth_getBlockReceipts") != 1 {
		t.Fatalf("eth_getBlockReceipts called %d times, want once, by hash", rpc.count("eth_getBlockReceipts"))
	}
}

// A log the decoder does not read is dropped, and is still held to its receipt's block and transaction and to what
// go-ethereum requires of a log; a removed one reaches the decoder, which refuses it.
func TestALogTheDecoderDoesNotReadIsStillChecked(t *testing.T) {
	fixture := newRPCSourceFixture(t)
	transfer := *fixture.receipt.Logs[0]
	for _, test := range []struct {
		name string
		edit func(log, receipt map[string]any)
		want string
	}{
		{"an honest one", func(map[string]any, map[string]any) {}, "[9]"},
		{"a removed one", func(log, _ map[string]any) { log["removed"] = true }, "[8 9]"},
		{"another block's", func(log, _ map[string]any) { log["blockHash"] = common.HexToHash("0xbad") }, "identity differs"},
		{"another height's", func(log, _ map[string]any) { log["blockNumber"] = "0x33" }, "identity differs"},
		{"another transaction's", func(log, _ map[string]any) { log["transactionHash"] = common.HexToHash("0xbad") }, "identity differs"},
		{"another index's", func(log, _ map[string]any) { log["transactionIndex"] = "0x1" }, "identity differs"},
		{"one with no address", func(log, _ map[string]any) { delete(log, "address") }, "has no address"},
		{"one with no topics", func(log, _ map[string]any) { delete(log, "topics") }, "has no address, topics"},
		{"one with null topics", func(log, _ map[string]any) { log["topics"] = nil }, "has no address, topics"},
		{"one with no index", func(log, _ map[string]any) { delete(log, "logIndex") }, "hash or index"},
		{"one with the first's index", func(log, _ map[string]any) { log["logIndex"] = "0x7" }, "invalid EVM observation: duplicate log index 7"},
		{"one with the transfer's index", func(log, _ map[string]any) { log["logIndex"] = "0x9" }, "invalid EVM observation: duplicate log index 9"},
		{"a transfer with the first's index", func(_, receipt map[string]any) {
			receipt["logs"].([]any)[2].(map[string]any)["logIndex"] = "0x7"
		}, "invalid EVM observation: duplicate log index 7"},
		{"one out of order", func(log, _ map[string]any) { log["logIndex"] = "0x1" }, "[9]"},
		{"a failed transaction's repeated index", func(log, receipt map[string]any) {
			log["logIndex"], receipt["status"] = "0x9", "0x0"
		}, "[]"},
		{"a null one", func(_, receipt map[string]any) { receipt["logs"].([]any)[1] = nil }, "receipt log 1 is nil"},
		{"a null first one", func(_, receipt map[string]any) { receipt["logs"].([]any)[0] = nil }, "receipt log 0 is nil"},
		{"a receipt that spells them Logs", func(_, receipt map[string]any) {
			receipt["Logs"] = receipt["logs"]
			delete(receipt, "logs")
		}, "[9]"},
		{"a receipt with null logs", func(_, receipt map[string]any) { receipt["logs"] = nil }, "missing required field 'logs'"},
		{"a receipt with no logs", func(_, receipt map[string]any) { delete(receipt, "logs") }, "missing required field 'logs'"},
	} {
		for _, method := range []string{"eth_getBlockReceipts " + fixture.block.Hash().Hex(), "eth_getTransactionReceipt " + fixture.tx.Hash().Hex()} {
			first, second := transfer, transfer
			first.Topics, second.Topics = []common.Hash{common.HexToHash("0xa1")}, []common.Hash{}
			first.Index, second.Index = 7, 8
			receipt := *fixture.receipt
			receipt.Logs = []*types.Log{&first, &second, &transfer}
			encoded, err := json.Marshal(&receipt)
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]any
			if err := json.Unmarshal(encoded, &fields); err != nil {
				t.Fatal(err)
			}
			test.edit(fields["logs"].([]any)[1].(map[string]any), fields)
			rpc := rawFixtureRPC(t, fixture)
			delete(rpc.results, "eth_getBlockReceipts "+fixture.block.Hash().Hex())
			if strings.HasPrefix(method, "eth_getBlockReceipts") {
				rpc.set(t, method, []any{fields})
			} else {
				rpc.set(t, method, fields)
			}
			envelope, err := sourceWith(t, rpc, fixture.chainID, nil).Block(t.Context(), 50)
			got := fmt.Sprint(err)
			if err == nil {
				kept := []uint64{}
				for _, log := range envelope.Observations[0].Logs {
					kept = append(kept, log.LogIndex)
				}
				got = fmt.Sprint(kept)
			}
			if !strings.Contains(got, test.want) {
				t.Errorf("%s by %s = %s, want %q", test.name, method, got, test.want)
			}
		}
	}
}

// An exchange's payout or an airdrop: every transfer of one receipt comes out, in order.
func TestEveryTransferOfAReceiptIsKept(t *testing.T) {
	fixture := newRPCSourceFixture(t)
	const transfers = 5_000
	receipt := *fixture.receipt
	receipt.Logs = make([]*types.Log, transfers)
	for index := range receipt.Logs {
		transfer := *fixture.receipt.Logs[0]
		transfer.Index = uint(index)
		receipt.Logs[index] = &transfer
	}
	for method, answer := range map[string]any{
		"eth_getBlockReceipts " + fixture.block.Hash().Hex():   []*types.Receipt{&receipt},
		"eth_getTransactionReceipt " + fixture.tx.Hash().Hex(): &receipt,
	} {
		rpc := rawFixtureRPC(t, fixture)
		delete(rpc.results, "eth_getBlockReceipts "+fixture.block.Hash().Hex())
		rpc.set(t, method, answer)
		envelope, err := sourceWith(t, rpc, fixture.chainID, nil).Block(t.Context(), 50)
		if err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		logs := envelope.Observations[0].Logs
		if len(logs) != transfers {
			t.Fatalf("%s kept %d transfers, want %d", method, len(logs), transfers)
		}
		for index, log := range logs {
			if log.LogIndex != uint64(index) {
				t.Fatalf("%s: transfer %d has log index %d", method, index, log.LogIndex)
			}
		}
	}
}

// Keys a receipt has no use for are held escaped, up to six times their length: they are bounded. A long value is not
// refused: some nodes put a failed transaction's revert data in its receipt.
func TestAReceiptsKeysAreBoundedAndItsValuesAreNot(t *testing.T) {
	receipt, err := json.Marshal(newRPCSourceFixture(t).receipt)
	if err != nil {
		t.Fatal(err)
	}
	for name, test := range map[string]struct {
		more string
		want error
	}{
		"one long key":  {`"` + strings.Repeat("<", 1<<20) + `":0`, httpclient.ErrResponseTooLarge},
		"many keys":     {strings.TrimSuffix(strings.Repeat(`"`+strings.Repeat("<", 60)+`":0,`, 1<<15), ","), httpclient.ErrResponseTooLarge},
		"a long revert": {`"revertReason":"0x` + strings.Repeat("00", 1<<20) + `","type":"0x2"`, nil},
	} {
		answer := strings.TrimSuffix(string(receipt), "}") + "," + test.more + "}"
		read, _, err := readReceipt(httpclient.NewJSONStream(strings.NewReader(answer), traceValueBytes))
		if !errors.Is(err, test.want) || err == nil && len(read.Logs) != 1 {
			t.Errorf("a receipt with %s = %v, want %v", name, err, test.want)
		}
	}
}

// A key a receipt repeats, in any spelling, reads as go-ethereum reads it: the last one wins.
func TestAReceiptsRepeatedKeyReadsAsGoEthereumReadsIt(t *testing.T) {
	receipt, err := json.Marshal(newRPCSourceFixture(t).receipt)
	if err != nil {
		t.Fatal(err)
	}
	view := func(receipt *types.Receipt, err error) string {
		if err != nil {
			return err.Error()
		}
		return fmt.Sprintf("status %d, %d gas, %d logs", receipt.Status, receipt.GasUsed, len(receipt.Logs))
	}
	for _, repeated := range []string{
		`"status":"0x0"`, `"Status":"0x0"`, `"Status":"0x0","status":"0x1"`, `"status":null`, `"GasUsed":"0x1"`,
		`"logs":null`, `"Logs":null`, `"log\u017f":null`, `"logs":[]`, `"Logs":[]`, `"logs":null,"Logs":[]`,
	} {
		answer := strings.TrimSuffix(string(receipt), "}") + "," + repeated + "}"
		var want types.Receipt
		wantErr := json.Unmarshal([]byte(answer), &want)
		got, _, err := readReceipt(httpclient.NewJSONStream(strings.NewReader(answer), traceValueBytes))
		if got, want := view(got, err), view(&want, wantErr); got != want {
			t.Errorf("a receipt that goes on with %s = %q, go-ethereum reads %q", repeated, got, want)
		}
	}
}
