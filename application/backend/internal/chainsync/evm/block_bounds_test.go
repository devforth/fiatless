package evm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	ethclient "github.com/devforth/fiatless/application/backend/internal/blockchains/ethereum/utils/client"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/httpclient"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

// Block 50 with its header and transactions member as edit leaves them, the block hash its header's.
func editedBlock50(t *testing.T, fixture rpcSourceFixture, edit func(header *types.Header, block map[string]any)) any {
	t.Helper()
	header := types.CopyHeader(fixture.header)
	var block map[string]any
	if err := json.Unmarshal(rawFixtureRPC(t, fixture).results["eth_getBlockByNumber 0x32"], &block); err != nil {
		t.Fatal(err)
	}
	edit(header, block)
	encoded, err := json.Marshal(header)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(encoded, &fields); err != nil {
		t.Fatal(err)
	}
	maps.Copy(block, fields)
	block["hash"] = header.Hash()
	return block
}

// A missing or null list read as an empty block, [] under a root that has transactions, and
// transactions under the empty root are each refused by name; an honest block, empty or not, reads.
func TestATransactionsListItsHeaderDisownsIsRefused(t *testing.T) {
	fixture := newRPCSourceFixture(t)
	for _, test := range []struct {
		name string
		edit func(*types.Header, map[string]any)
		want string
	}{
		{"no transactions member", func(_ *types.Header, block map[string]any) { delete(block, "transactions") },
			"has no transactions list"},
		{"a null transactions member", func(_ *types.Header, block map[string]any) { block["transactions"] = nil },
			"has no transactions list"},
		{"[] under a root with transactions", func(_ *types.Header, block map[string]any) {
			block["transactions"] = []any{}
		}, "lists 0 transactions under transactions root 0x0000"},
		{"transactions under the empty root", func(header *types.Header, _ map[string]any) {
			header.TxHash = types.EmptyTxsHash
		}, "lists 1 transactions under transactions root " + types.EmptyTxsHash.Hex()},
		{"an honest block", func(*types.Header, map[string]any) {}, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			rpc := rawFixtureRPC(t, fixture)
			rpc.set(t, "eth_getBlockByNumber 0x32", editedBlock50(t, fixture, test.edit))
			_, err := (&RPCSource{}).readRawBlock(context.Background(), rpc, 50)
			if (err == nil) != (test.want == "") || err != nil && !strings.Contains(err.Error(), test.want) {
				t.Fatalf("read = %v, want %q", err, test.want)
			}
		})
	}
	rpc := rawFixtureRPC(t, fixture)
	emptyBlock50(t, rpc, fixture)
	if read, err := (&RPCSource{}).readRawBlock(context.Background(), rpc, 50); err != nil || len(read.transactions) != 0 {
		t.Fatalf("an honest empty block = %d transactions, %v; want it read", len(read.transactions), err)
	}
}

// A field the conversion needs is required as each entry decodes: hashed entries with no sender or value were held
// whole until conversion refused the first.
func TestAnEntryMissingAFieldItsConversionNeedsIsRefusedAsItDecodes(t *testing.T) {
	complete := `{"hash":"0x` + strings.Repeat("1", 64) + `","from":"0x` + strings.Repeat("a", 40) +
		`","value":"0x0","v":"0x1b"}`
	for field, want := range map[string]string{"from": "has no sender", "value": "has no value", "v": "reports no v"} {
		var shorn map[string]any
		if err := json.Unmarshal([]byte(complete), &shorn); err != nil {
			t.Fatal(err)
		}
		delete(shorn, field)
		entry, err := json.Marshal(shorn)
		if err != nil {
			t.Fatal(err)
		}
		var body struct {
			Transactions rpcTransactions `json:"transactions"`
		}
		// Past the incomplete entry is one no decode survives: the list stops at the incomplete one.
		raw := `{"transactions":[` + complete + `,` + string(entry) + `,{"hash":7}]}`
		if err := json.Unmarshal([]byte(raw), &body); err == nil || !strings.Contains(err.Error(), "transaction 1: ") ||
			!strings.Contains(err.Error(), want) {
			t.Fatalf("an entry with no %s = %v, want transaction 1 refused as %q", field, err, want)
		}
	}
}

// eth_getBlockReceipts is decoded a receipt at a time and refused past the block's count, before the next
// receipt decodes.
func TestBlockReceiptsPastTheBlocksCountAreRefusedBeforeTheyDecode(t *testing.T) {
	fixture := newRPCSourceFixture(t)
	rpc := rawFixtureRPC(t, fixture)
	receipt, err := json.Marshal(fixture.receipt)
	if err != nil {
		t.Fatal(err)
	}
	rpc.mu.Lock()
	rpc.results["eth_getBlockReceipts "+fixture.block.Hash().Hex()] = json.RawMessage(`[` + string(receipt) + `,{"logs":7}]`)
	rpc.mu.Unlock()
	_, err = sourceWith(t, rpc, fixture.chainID, nil).Block(context.Background(), 50)
	if !errors.Is(err, httpclient.ErrTooManyRows) {
		t.Fatalf("two receipts for one transaction = %v, want the second refused unread", err)
	}
}

// A receipt fewer than the block's transactions refuses the answer: none is read without its receipt.
func TestBlockReceiptsShortOfTheBlocksCountAreRefused(t *testing.T) {
	block, rpc := receiptBlock(60_000_000, 2), newRawFakeRPC(nil)
	rpc.set(t, "eth_getBlockReceipts "+block.hash.Hex(),
		[]*types.Receipt{{TxHash: block.transactions[0].Hash, Logs: []*types.Log{}}})
	receipts, _, err := (&RPCSource{rpc: rpc}).blockReceipts(t.Context(), block)
	if err == nil || !strings.Contains(err.Error(), "returned 1 receipts for 2 transactions") {
		t.Fatalf("one receipt for two transactions = %d receipts, %v; want the answer refused", len(receipts), err)
	}
}

// Of a receipt's logs only the first and the transfers are held, whatever their number.
func TestAReceiptHoldsOnlyItsFirstLogAndItsTransfers(t *testing.T) {
	receipt := *newRPCSourceFixture(t).receipt
	transfer := *receipt.Logs[0]
	receipt.Logs = nil
	for index := range uint(4) {
		log := transfer
		if log.Index = index; index != 2 {
			log.Topics = []common.Hash{}
		}
		receipt.Logs = append(receipt.Logs, &log)
	}
	encoded, err := json.Marshal(&receipt)
	if err != nil {
		t.Fatal(err)
	}
	read, _, err := readReceipt(httpclient.NewJSONStream(strings.NewReader(string(encoded)), traceValueBytes))
	if err != nil || len(read.Logs) != 2 || !erc20Transfer(read.Logs[1]) {
		t.Fatalf("the reader holds %+v, %v; want the first log and the transfer", read, err)
	}
}

// Streams its receipts answer a part a read, through the transport that counts a read's budget.
type partsRPC struct {
	*rawFakeRPC
	parts []string
}

func (r *partsRPC) RoundTrip(*http.Request) (*http.Response, error) {
	var parts []io.Reader
	for _, part := range r.parts {
		parts = append(parts, strings.NewReader(part))
	}
	return &http.Response{Body: io.NopCloser(io.MultiReader(parts...))}, nil
}

func (r *partsRPC) StreamCall(ctx context.Context, method string, _ []any, read func(*httpclient.JSONStream) error) error {
	if method != "eth_getBlockReceipts" {
		return methodMissing(method)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://node.invalid", nil)
	if err != nil {
		return err
	}
	response, err := httpclient.NewRateLimitedTransport(0, r).RoundTrip(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	return read(httpclient.NewJSONStream(response.Body, traceValueBytes))
}

// The part that passes a read ahead's budget is exactly one log, the transfer, so what follows it still parses and
// still fits: the block is refused, never read without that transfer. Go's present JSON decoder remembers the refusal
// by itself; its older one (GOEXPERIMENT=nojsonv2) does not.
func TestReceiptsWhoseMiddlePartIsRefusedAreNeverReadWithoutItsTransfer(t *testing.T) {
	fixture := newRPCSourceFixture(t)
	receipt, transfer := *fixture.receipt, *fixture.receipt.Logs[0]
	first := transfer
	first.Topics, transfer.Index = []common.Hash{}, first.Index+1
	receipt.Logs = []*types.Log{&first, &transfer}
	answer, err := json.Marshal([]*types.Receipt{&receipt})
	if err != nil {
		t.Fatal(err)
	}
	log, err := json.Marshal(&transfer)
	if err != nil {
		t.Fatal(err)
	}
	middle := "," + string(log)
	before, after, found := strings.Cut(string(answer), middle)
	if !found || len(after) >= len(middle) {
		t.Fatalf("the answer %s has no transfer longer than what follows it", answer)
	}
	source := sourceWith(t, &partsRPC{rawFixtureRPC(t, fixture), []string{before, middle, after}}, fixture.chainID, nil)
	for budget, want := range map[int]error{len(answer): nil, len(before) + len(middle) - 1: httpclient.ErrOverReadBudget} {
		envelope, err := source.Block(httpclient.WithReadBudget(t.Context(), int64(budget)), 50)
		if !errors.Is(err, want) || err == nil && len(envelope.Observations[0].Logs) != 1 {
			t.Errorf("%d bytes of receipts on a budget of %d = %+v, %v; want %v", len(answer), budget,
				envelope.Observations, err, want)
		}
	}
}

// A node with no eth_getBlockReceipts that answers each receipt with about size bytes of empty logs, read through
// the restricted client; sent counts the bytes it wrote.
func receiptNode(t *testing.T, size int) (*RPCSource, *atomic.Int64) {
	t.Helper()
	log := `{"address":"0x3000000000000000000000000000000000000003","topics":[],"data":"0x","blockNumber":"0x32",` +
		`"transactionHash":"0x` + strings.Repeat("1", 64) + `","transactionIndex":"0x0","blockHash":"0x` +
		strings.Repeat("2", 64) + `","removed":false,"logIndex":"0x%x"}`
	var list strings.Builder
	for index := 0; list.Len() < size; index++ {
		if index > 0 {
			list.WriteByte(',')
		}
		fmt.Fprintf(&list, log, index)
	}
	logs := list.String()
	sent := &atomic.Int64{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params []string        `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		// Written in parts, so the answers' bytes are on the wire and not on this process's heap.
		parts := []string{fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"error":{"code":-32601,"message":"the method %s does `+
			`not exist/is not available"}}`, request.ID, request.Method)}
		if request.Method == "eth_getTransactionReceipt" && len(request.Params) == 1 {
			parts = []string{fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"cumulativeGasUsed":"0x1","logsBloom":"0x%s",`+
				`"status":"0x1","gasUsed":"0x1","transactionHash":"%s","logs":[`, request.ID, strings.Repeat("0", 512),
				request.Params[0]), logs, `]}}`}
		}
		for _, part := range parts {
			written, _ := io.WriteString(w, part)
			sent.Add(int64(written))
		}
	}))
	t.Cleanup(server.Close)
	client, err := ethclient.NewRestrictedEthereumClient(server.URL, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	return &RPCSource{rpc: client, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}, sent
}

func receiptBlock(gasLimit uint64, transactions int) blockRead {
	block := blockRead{hash: common.HexToHash("0x2222"), gasLimit: gasLimit, transactions: make([]nodeTransaction, transactions)}
	for index := range block.transactions {
		block.transactions[index].Hash = common.BigToHash(big.NewInt(int64(index + 1)))
	}
	return block
}

// Read one at a time, a block's receipts share one budget, what its gas limit lets an honest block hold; past
// it the read is a named wait. A read ahead keeps its own share and is not named for it.
func TestReceiptsReadOneAtATimeShareTheBlocksBudget(t *testing.T) {
	source, _ := receiptNode(t, 1<<20)
	if receipts, _, err := source.blockReceipts(t.Context(), receiptBlock(60_000_000, receiptWorkers)); err != nil ||
		len(receipts) != receiptWorkers {
		t.Fatalf("%d MiB of receipts at a 60M gas limit = %d receipts, %v; want them read", receiptWorkers,
			len(receipts), err)
	}
	_, _, err := source.blockReceipts(t.Context(), receiptBlock(0, receiptWorkers))
	requireReadFailure(t, err, NodeResponseTooLarge)
	if !errors.Is(err, httpclient.ErrOverReadBudget) || !strings.Contains(err.Error(), "bytes a block of gas limit 0 holds") {
		t.Fatalf("%d MiB of receipts at gas limit 0 = %v, want them past its budget", receiptWorkers, err)
	}
	ahead := httpclient.WithReadBudget(t.Context(), 2<<20)
	if _, _, err = source.blockReceipts(ahead, receiptBlock(60_000_000, receiptWorkers)); !errors.Is(err,
		httpclient.ErrOverReadBudget) || errors.As(err, new(*scan.ReadFailure)) {
		t.Fatalf("a read ahead past its share = %v, want it over that share and unnamed", err)
	}
}

// A hostile node's heap input: eight receipts of 24 MiB at once, each under its own 256 MiB ceiling,
// held some 5.5 GiB at that ceiling. They now share the block's budget and are refused by name past it.
func TestConcurrentReceiptAnswersShareOneBudgetWithBoundedHeap(t *testing.T) {
	testutil.Budget(t)
	const perAnswer = 24 << 20
	source, sent := receiptNode(t, perAnswer)
	block := receiptBlock(30_000_000, receiptWorkers)
	var err error
	grew := liveHeapGrowth(func() { _, _, err = source.blockReceipts(context.Background(), block) })
	budget := receiptsBudget(block.gasLimit)
	t.Logf("%d receipt answers of %d MiB, budget %d MiB: %d MiB sent, live heap +%d MiB, %v", receiptWorkers,
		perAnswer>>20, budget>>20, sent.Load()>>20, grew>>20, err)
	requireReadFailure(t, err, NodeResponseTooLarge)
	if grew > uint64(4*budget) {
		t.Fatalf("the live heap grew %d MiB under a %d MiB budget", grew>>20, budget>>20)
	}
}

// The densest honest block, empty LOG0s at 375 gas each in geth's form, at each configured network's gas limit
// (Ethereum 200M from Amsterdam on, BSC 80M on 2026-12-30, Base 40M since its Denim upgrade) stays under its budget,
// with half as much again to spare, on Ethereum a quarter, for a client whose JSON says more about each log.
func TestTheDensestHonestReceiptsOfEachConfiguredNetworkFitItsBudget(t *testing.T) {
	for network, limit := range map[string]struct {
		gas           uint64
		spareQuarters int64
	}{"Ethereum": {200_000_000, 1}, "BSC": {80_000_000, 2}, "Base": {40_000_000, 2}} {
		gasLimit := limit.gas
		logs := gasLimit / 375
		widest := &types.Log{Address: common.HexToAddress("0x3000000000000000000000000000000000000003"),
			Topics: []common.Hash{}, Data: []byte{}, BlockNumber: 1 << 40, TxHash: common.HexToHash("0x1"),
			TxIndex: 1 << 20, BlockHash: common.HexToHash("0x2"), BlockTimestamp: 1 << 40, Index: uint(logs)}
		encoded, err := json.Marshal(widest)
		if err != nil {
			t.Fatal(err)
		}
		receipt, err := json.Marshal(&types.Receipt{Status: 1, TxHash: common.HexToHash("0x1"), Logs: []*types.Log{}})
		if err != nil {
			t.Fatal(err)
		}
		answer := int64(len(receipt)) + int64(logs)*int64(len(encoded)+1)
		budget := receiptsBudget(gasLimit)
		t.Logf("%s at %dM gas: %d logs of %d bytes, %d MB of receipts; budget %d MB (%.2f bytes a gas)", network,
			gasLimit/1_000_000, logs, len(encoded)+1, answer/1_000_000, budget/1_000_000,
			float64(answer)/float64(gasLimit))
		if answer*(4+limit.spareQuarters)/4 > budget || budget > ethclient.MaxAnswerBytes {
			t.Fatalf("%s: %d bytes of honest receipts against a %d-byte budget", network, answer, budget)
		}
	}
	// The budget's cap is one answer's ceiling, which the client keeps and this package cannot import.
	if answerCeiling != ethclient.MaxAnswerBytes || receiptsBudget(1<<62) != ethclient.MaxAnswerBytes {
		t.Fatalf("the receipts budget caps at %d, the client's ceiling is %d", answerCeiling, ethclient.MaxAnswerBytes)
	}
}

// A node gone silent after the block's last receipt or trace, before the list ends: the read ends at the run's
// deadline and says so, not that the node sent a row too many.
func TestANodeSilentAfterTheLastRowIsReadToTheDeadline(t *testing.T) {
	block := receiptBlock(60_000_000, 1)
	receipt := &types.Receipt{Status: types.ReceiptStatusSuccessful, TxHash: block.transactions[0].Hash, Logs: []*types.Log{}}
	encoded, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	rows := map[string]string{"eth_getBlockReceipts": string(encoded),
		"debug_traceBlockByNumber": `{"result":{"type":"CALL","from":"0x01","to":"0x02","value":"0x0"}}`}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Method string `json:"method"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode request: %v", err)
		}
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":[`+rows[request.Method])
		_ = http.NewResponseController(w).Flush()
		// A read that outlives its deadline ends here, with another error.
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	t.Cleanup(server.Close)
	client, err := ethclient.NewRestrictedEthereumClient(server.URL, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	source := &RPCSource{rpc: client}
	for method, read := range map[string]func(context.Context) error{
		"eth_getBlockReceipts": func(ctx context.Context) error {
			_, _, err := source.readBlockReceipts(ctx, client, block)
			return err
		},
		"debug_traceBlockByNumber": func(ctx context.Context) error {
			_, err := source.traceBlock(ctx, client, traceModeCallTracer, 50, block, []*types.Receipt{receipt})
			return err
		},
	} {
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		if err := read(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s from a node gone silent = %v, want the deadline", method, err)
		}
		cancel()
	}
}

// A trace has no size to hold it to: one far past the budget of the read it belongs to is read to its end.
func TestATraceMeetsNoSizeLimit(t *testing.T) {
	const entries = 1001
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":[`+strings.Repeat(`{"calls":[]},`, entries-1)+`{}]}`)
	}))
	t.Cleanup(server.Close)
	client, err := ethclient.NewRestrictedEthereumClient(server.URL, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	read := 0
	err = (&RPCSource{rpc: client}).traceCall(httpclient.WithReadBudget(t.Context(), 1<<10), client,
		"debug_traceBlockByNumber", []any{"0x32"}, func(stream *httpclient.JSONStream) error {
			return readTraceList(stream, func() error { read++; return stream.Skip() })
		})
	if err != nil || read != entries {
		t.Fatalf("read %d traces of %d on a budget of 1 KiB: %v", read, entries, err)
	}
}
