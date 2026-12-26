package evm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"math/big"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	ethclient "github.com/devforth/fiatless/application/backend/internal/blockchains/ethereum/utils/client"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/httpclient"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

// The node takes the trace and never answers inside the caller's time, as a node streaming gigabytes does.
type stallingTrace struct{ *rawFakeRPC }

func (s stallingTrace) CallContext(ctx context.Context, result any, method string, args ...any) error {
	if method == "debug_traceBlockByNumber" {
		<-ctx.Done()
		return ctx.Err()
	}
	return s.rawFakeRPC.CallContext(ctx, result, method, args...)
}

// Once the block and its receipts are read, a trace the node does not finish is named, so its door can
// find it; before, each of these was read_block_failed.
func TestATraceTheNodeDoesNotFinishIsNamed(t *testing.T) {
	for name, answer := range map[string]error{
		"its tracer timed out":            executionTimeout,
		"its tracer failed":               &fakeRPCError{code: -32000, message: "tracing failed: out of memory"},
		"the connection dropped":          errors.New("ethereum restricted RPC request failed"),
		"the answer broke off":            io.ErrUnexpectedEOF,
		"a transaction's own error":       nil,
		"the run ended mid-answer":        context.DeadlineExceeded,
		"pruned state, still named apart": nil,
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newRPCSourceFixture(t)
			rpc := rawFixtureRPC(t, fixture)
			var node RPC = rpc
			ctx := context.Background()
			switch name {
			case "a transaction's own error":
				rpc.set(t, "debug_traceBlockByNumber 0x32", []any{map[string]any{"txHash": fixture.tx.Hash(),
					"error": "execution timeout"}})
			case "the run ended mid-answer":
				node = stallingTrace{rpc}
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 50*time.Millisecond)
				defer cancel()
			case "pruned state, still named apart":
				rpc.errs["debug_traceBlockByNumber 0x32"] = prunedStateAnswers[0]
			default:
				rpc.errs["debug_traceBlockByNumber 0x32"] = answer
			}
			source := configuredSource(t, node, withChain(RPCSourceConfig{}, fixture.chainID, "debug_traceBlockByNumber"))
			_, err := source.Block(ctx, 50)
			if name == "pruned state, still named apart" {
				requireReadFailure(t, err, NodeStateUnavailable)
				return
			}
			requireReadFailure(t, err, NodeTraceFailed)
			if answer != nil && !errors.Is(err, answer) {
				t.Fatalf("error = %v, want the node's own answer kept", err)
			}
			if name == "a transaction's own error" && !strings.Contains(err.Error(), "trace 0: execution timeout") {
				t.Fatalf("error = %v, want the transaction the node could not trace", err)
			}
		})
	}
}

var executionTimeout = &fakeRPCError{code: -32000, message: "execution timeout"}

const (
	// The live scanner cuts a run at its budget.
	aloneBudget = 8 * time.Second
	aloneWallet = "0x4000000000000000000000000000000000000004"
	// How the chain names a test call among what the node was asked.
	testCall = "test call"
)

type aloneTransaction struct {
	name     string
	gas      uint64
	reverted bool
}

var (
	small    = aloneTransaction{name: "small", gas: 50_000}
	medium   = aloneTransaction{name: "medium", gas: 90_000}
	callLoop = aloneTransaction{name: "call loop", gas: 16_000_000}

	errDropped = errors.New("ethereum restricted RPC request failed")
	errAway    = errors.New("the database is away")
)

func (tx aloneTransaction) hash() common.Hash { return crypto.Keccak256Hash([]byte(tx.name)) }

type aloneBlock struct {
	number       uint64
	hash         common.Hash
	transactions []aloneTransaction
	// Where a transaction is, by its hash.
	index    map[string]int
	answer   map[string]any
	receipts []*types.Receipt
}

// A chain of the test's own blocks under the live scanner's runs, on a clock that only the runs and the node's answers
// move. Unless the test says otherwise no block traces whole, and each transaction and the test call do.
type aloneChain struct {
	RPC
	t       *testing.T
	source  *RPCSource
	records *recordingHandler
	// The scanner's poll, the network's confirmations, the node's head and the method it is read with.
	cycle  time.Duration
	count  uint64
	head   func() uint64
	method string
	// When the run began, and how much of it the node's answers took.
	now    time.Time
	spent  time.Duration
	pauses []time.Duration
	blocks map[uint64]*aloneBlock
	// The block the scanner reads, and those that trace whole.
	reading uint64
	whole   map[uint64]bool
	// Every trace asked, as "block 50", testCall or a transaction's name; how long each takes and what the node says in
	// place of the trace, an error or another answer; and the methods it refuses.
	traced []string
	// Whom the test calls went to.
	nobodies []any
	node     func(asked string) (time.Duration, any)
	refuses  func(method string) error
	// Until then the node answers nothing at all.
	down time.Time
	// What a read before a reorg stored, and what is on record as read without internal transfers.
	stored             []InternalTransfer
	storeAway, recAway error
	recorded           []string
}

func newAloneChain(t *testing.T) *aloneChain {
	t.Helper()
	chain := &aloneChain{t: t, cycle: 10 * time.Second, count: 12, head: func() uint64 { return 1_000_000 },
		method: "debug_traceBlockByNumber", now: time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC),
		blocks: map[uint64]*aloneBlock{}, whole: map[uint64]bool{}}
	chain.restart(chain)
	return chain
}

// A chain whose node answers "execution timeout" for the call loop.
func newLoopChain(t *testing.T, transactions ...aloneTransaction) *aloneChain {
	t.Helper()
	chain := newAloneChain(t)
	chain.block(50, "", transactions...)
	chain.fails(executionTimeout, callLoop)
	return chain
}

func (c *aloneChain) fails(answer any, transactions ...aloneTransaction) {
	c.node = func(asked string) (time.Duration, any) {
		if slices.ContainsFunc(transactions, func(tx aloneTransaction) bool { return tx.name == asked }) {
			return 0, answer
		}
		return 0, nil
	}
}

// A new process: a source that remembers nothing.
func (c *aloneChain) restart(node RPC) {
	c.t.Helper()
	logger, records := recordingLogger()
	source, err := NewRPCSource(node, RPCSourceConfig{ChainID: big.NewInt(1337), Logger: logger, RequireTraces: true,
		TraceMethod: c.method, Clock: c.clock,
		Confirmations: func(context.Context) (uint64, error) { return c.count, nil },
		StoredTransfers: func(_ context.Context, block, tx string) ([]InternalTransfer, error) {
			if block == c.blocks[c.reading].hash.Hex() && tx == callLoop.hash().Hex() {
				return c.stored, c.storeAway
			}
			return nil, c.storeAway
		},
		RecordUntraced: func(_ context.Context, position uint64, block string, transactions []string) error {
			if c.recAway == nil {
				c.recorded = append(c.recorded, fmt.Sprint(position, " ", block, " ", transactions))
			}
			return c.recAway
		}})
	if err != nil {
		c.t.Fatal(err)
	}
	c.source, c.records = source, records
}

// The run's own context, which ends when the node's answers used it up.
type aloneRun struct {
	context.Context
	chain *aloneChain
}

func (r aloneRun) Err() error {
	if r.chain.spent >= aloneBudget {
		return context.DeadlineExceeded
	}
	return nil
}

func (c *aloneChain) clock() time.Time { return c.now.Add(c.spent) }

func (c *aloneChain) HeaderByNumber(_ context.Context, number *big.Int) (*types.Header, error) {
	if number != nil || c.clock().Before(c.down) {
		return nil, errDropped
	}
	return &types.Header{Number: new(big.Int).SetUint64(c.head())}, nil
}

func (c *aloneChain) CallContext(_ context.Context, result any, method string, args ...any) error {
	answer, err := c.answer(method, args)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(answer)
	if err != nil {
		return err
	}
	return json.Unmarshal(payload, result)
}

func (c *aloneChain) answer(method string, args []any) (any, error) {
	if c.clock().Before(c.down) {
		return nil, errDropped
	}
	// The scanner asks for nothing outside the block it reads.
	block, asked, trace := c.blocks[c.reading], "", any(nil)
	switch method {
	case "eth_getBlockByNumber":
		return block.answer, nil
	case "eth_getBlockReceipts":
		return block.receipts, nil
	case "debug_traceCall", "trace_call":
		// Each goes to another address, so that no cache answers it.
		to := reflect.ValueOf(args[0]).MapIndex(reflect.ValueOf("to")).Interface()
		if slices.Contains(c.nobodies, to) {
			c.t.Errorf("a second test call to %v", to)
		}
		c.nobodies = append(c.nobodies, to)
		empty, parent := map[string]any{"from": common.Address{}, "to": to}, hexutil.EncodeUint64(c.reading-1)
		want := []any{empty, parent, map[string]any{"tracer": "callTracer"}}
		asked, trace = testCall, map[string]any{"type": "CALL"}
		if method == "trace_call" {
			want, trace = []any{empty, []string{"trace"}, parent}, map[string]any{"trace": []any{map[string]any{"type": "call"}}}
		}
		if fmt.Sprint(args) != fmt.Sprint(want) {
			c.t.Errorf("the test call asks %v, want %v", args, want)
		}
	default:
		of := func(index int) any {
			if strings.HasPrefix(method, "trace_") {
				return parityOf(block, index)
			}
			return callTracerOf(int64(index) + 1)
		}
		if index, one := block.index[fmt.Sprint(args[0])]; one {
			asked, trace = block.transactions[index].name, of(index)
			break
		}
		if asked, trace = fmt.Sprint("block ", block.number), executionTimeout; c.whole[block.number] {
			traces := []any{}
			for index, tx := range block.transactions {
				traces = append(traces, map[string]any{"txHash": tx.hash(), "result": of(index)})
			}
			trace = traces
		}
	}
	if c.traced = append(c.traced, asked); c.refuses != nil {
		if err := c.refuses(method); err != nil {
			return nil, err
		}
	}
	if c.node != nil && c.spent < aloneBudget {
		took, says := c.node(asked)
		if c.spent += took; says != nil {
			trace = says
		}
	}
	if c.spent >= aloneBudget {
		c.spent = aloneBudget
		return nil, context.DeadlineExceeded
	}
	if err, failed := trace.(error); failed {
		return nil, err
	}
	return trace, nil
}

func callTracerOf(value int64) any {
	return map[string]any{"type": "CALL", "from": "0x5000000000000000000000000000000000000005",
		"to": "0x6000000000000000000000000000000000000006", "value": "0x7", "calls": []any{map[string]any{"type": "CALL",
			"from": "0x6000000000000000000000000000000000000006", "to": aloneWallet, "value": hexutil.EncodeUint64(uint64(value))}}}
}

func parityOf(block *aloneBlock, index int) any {
	trace := func(address []int, from, to string, value int) any {
		return map[string]any{"type": "call", "traceAddress": address, "blockHash": block.hash, "transactionHash": block.transactions[index].hash(),
			"transactionPosition": index, "action": map[string]any{"callType": "call", "from": from, "to": to,
				"value": hexutil.EncodeUint64(uint64(value))}}
	}
	return []any{trace([]int{}, "0x5000000000000000000000000000000000000005", "0x6000000000000000000000000000000000000006", 7),
		trace([]int{0}, "0x6000000000000000000000000000000000000006", aloneWallet, index+1)}
}

// A child of the block set before it. Each transaction moves its index plus one to the wallet.
func (c *aloneChain) block(number uint64, salt string, transactions ...aloneTransaction) {
	c.t.Helper()
	header := &types.Header{ParentHash: common.HexToHash("0x1111"), Number: new(big.Int).SetUint64(number),
		Difficulty: new(big.Int), GasLimit: 30_000_000, Time: 1_720_000_000 + number, BaseFee: big.NewInt(9), Extra: []byte(salt)}
	if before := c.blocks[number-1]; before != nil {
		header.ParentHash = before.hash
	}
	if len(transactions) == 0 {
		header.TxHash, header.ReceiptHash = types.EmptyTxsHash, types.EmptyReceiptsHash
	}
	encoded, err := json.Marshal(header)
	if err != nil {
		c.t.Fatal(err)
	}
	block := &aloneBlock{number: number, hash: header.Hash(), transactions: transactions, index: map[string]int{},
		receipts: []*types.Receipt{}}
	if err := json.Unmarshal(encoded, &block.answer); err != nil {
		c.t.Fatal(err)
	}
	listed := []any{}
	for index, tx := range transactions {
		block.index[tx.hash().Hex()] = index
		receipt := &types.Receipt{Type: types.DynamicFeeTxType, Status: types.ReceiptStatusSuccessful, GasUsed: tx.gas,
			EffectiveGasPrice: big.NewInt(10), TxHash: tx.hash(), BlockHash: block.hash, BlockNumber: header.Number,
			TransactionIndex: uint(index), Logs: []*types.Log{}}
		if tx.reverted {
			receipt.Status = types.ReceiptStatusFailed
		}
		block.receipts = append(block.receipts, receipt)
		listed = append(listed, map[string]any{"hash": tx.hash(), "from": "0x5000000000000000000000000000000000000005",
			"to": "0x6000000000000000000000000000000000000006", "value": "0x7", "input": "0x01", "type": "0x2",
			"gasPrice": "0xa", "chainId": hexutil.Uint64(1337), "blockHash": block.hash, "blockNumber": hexutil.Uint64(number),
			"transactionIndex": hexutil.Uint64(index)})
	}
	block.answer["hash"], block.answer["transactions"], block.answer["uncles"] = block.hash, listed, []any{}
	c.blocks[number] = block
}

// One run of the live scanner from the block to the last, and what the runtime does with its outcome.
func (c *aloneChain) runTo(number, last uint64) (read [][]Observation, err error) {
	c.t.Helper()
	c.spent = 0
	asked := len(c.traced)
	for ; err == nil && number <= last; number++ {
		c.reading = number
		var envelope scan.BlockEnvelope[Observation]
		if envelope, err = c.source.Block(aloneRun{context.Background(), c}, number); err == nil {
			read = append(read, envelope.Observations)
		}
	}
	var failure *scan.ReadFailure
	switch {
	case errors.Is(err, ErrTraceBackedOff):
		if len(read) == 0 && len(c.traced) != asked {
			c.t.Fatalf("inside the pause the node was asked %v", c.traced[asked:])
		}
	case errors.As(err, &failure) && failure.Reason == NodeTraceFailed && !errors.Is(err, ErrTracingAlone):
		if until := c.source.BackOffTrace(); !until.IsZero() {
			c.pauses = append(c.pauses, until.Sub(c.clock()))
		}
	}
	c.now, c.spent = c.now.Add(c.cycle), 0
	return read, err
}

func (c *aloneChain) run(number uint64) ([]Observation, error) {
	c.t.Helper()
	read, err := c.runTo(number, number)
	if err != nil {
		return nil, err
	}
	return read[0], nil
}

// Runs the scanner until it read the block, and fails unless each transaction moved what is wanted, its index plus one
// or nothing. Returns how long the block held the scanner.
func (c *aloneChain) reads(number uint64, want ...int64) (held time.Duration) {
	c.t.Helper()
	var observations []Observation
	err := errors.New("not run")
	for started := c.now; err != nil; {
		if held = c.now.Sub(started); held > 2*time.Hour {
			c.t.Fatalf("block %d is still not read after two hours: %v", number, err)
		}
		observations, err = c.run(number)
	}
	for index, value := range want {
		moved := []InternalTransfer{{TracePath: "0", From: "0x6000000000000000000000000000000000000006", To: aloneWallet,
			ValueAtomic: fmt.Sprint(value)}}
		if value == 0 {
			moved = nil
		}
		if !reflect.DeepEqual(observations[index].InternalTransfers, moved) {
			c.t.Fatalf("transaction %d moved %#v, want %d", index, observations[index].InternalTransfers, value)
		}
	}
	return held
}

// Runs the scanner that long; the last of its runs that asked the node ends as the reason names, in these words.
func (c *aloneChain) waits(number uint64, wait time.Duration, reason, says string) {
	c.t.Helper()
	var last error
	for started := c.now; c.now.Sub(started) < wait || last == nil; {
		observations, err := c.run(number)
		if err == nil {
			c.t.Fatalf("block %d was read, as %#v", number, observations)
		}
		if !errors.Is(err, ErrTraceBackedOff) && !errors.Is(err, ErrTracingAlone) {
			last = err
		}
	}
	requireReadFailure(c.t, last, reason)
	if named := c.named(); !strings.Contains(last.Error(), says) || len(named) != 0 || len(c.recorded) != 0 {
		c.t.Fatalf("waits as %v, want %q in it; warnings %q, on record %q", last, says, named, c.recorded)
	}
}

// Runs the scanner until the node was asked for the transaction's trace in that many rounds.
func (c *aloneChain) runUntilAsked(number uint64, tx aloneTransaction, rounds int) {
	c.t.Helper()
	for range 1000 {
		if c.asked(tx) >= rounds {
			return
		}
		_, err := c.run(number)
		requireReadFailure(c.t, err, NodeTraceFailed)
	}
	c.t.Fatalf("asked %v", c.order())
}

// What the node was asked, one asked again at once as one.
func (c *aloneChain) order() []string { return slices.Compact(slices.Clone(c.traced)) }

func (c *aloneChain) asked(tx aloneTransaction) (asked int) {
	for _, trace := range c.order() {
		if trace == tx.name {
			asked++
		}
	}
	return asked
}

func (c *aloneChain) named() (named []string) {
	for _, record := range c.records.records {
		if record.Level == slog.LevelWarn {
			line := record.Message
			record.Attrs(func(attr slog.Attr) bool { line += " " + attr.String(); return true })
			named = append(named, line)
		}
	}
	return named
}

// The scanner goes on by itself: a block of 250 is finished over several runs, only the one transaction no node
// traces loses its internal transfers, and the log names it.
func TestABlockWithOneUntraceableTransactionIsReadByItself(t *testing.T) {
	const bad = 100
	chain := newAloneChain(t)
	transactions, want := make([]aloneTransaction, 250), make([]int64, 250)
	for index := range transactions {
		transactions[index] = aloneTransaction{name: fmt.Sprint("tx ", index), gas: uint64(21_000 + (index*7919)%200_000),
			reverted: index%50 == 49}
		if want[index] = int64(index) + 1; index == bad || transactions[index].reverted {
			want[index] = 0
		}
	}
	transactions[bad] = callLoop
	chain.block(50, "", transactions...)
	chain.node = func(asked string) (time.Duration, any) {
		if asked == "block 50" || asked == callLoop.name {
			return 5 * time.Second, executionTimeout
		}
		return 70 * time.Millisecond, nil
	}
	held := chain.reads(50, want...)
	// The block twice and between the rounds, each of the 244 others once, the cheapest first, and the loop in three
	// rounds; what a run's end cuts is asked again. A reverted one moved nothing and is not asked.
	asked, runs := chain.order(), int(held/chain.cycle)+1
	t.Logf("held the scanner %s, asked %d traces", held, len(asked))
	round := []string{"block 50", testCall, callLoop.name, testCall}
	if !slices.Equal(asked[len(asked)-8:], slices.Concat(round, round)) ||
		!slices.Equal(asked[:4], []string{"block 50", testCall, "tx 0", "tx 177"}) || len(asked) > 1+244+2*3+2+2*runs ||
		chain.asked(transactions[49]) != 0 || held > 3*time.Minute {
		t.Fatalf("asked %v", asked)
	}
	if named := chain.named(); len(named) != 1 ||
		!strings.Contains(named[0], "chain_id=1337 block=50 txs=["+callLoop.hash().Hex()+"]") {
		t.Fatalf("warnings %q; want the one transaction named", named)
	}
	// Its own transfer, outcome and fee are kept, and a step that could not write the block reads it from the same answers.
	before := len(chain.traced)
	again, err := chain.run(50)
	if err != nil || len(chain.traced) != before || again[bad].ValueAtomic != "7" || !again[bad].Succeeded ||
		again[bad].FeeAtomic != "160000000" {
		t.Fatalf("read again: %v, %d traces more, %#v", err, len(chain.traced)-before, again[bad])
	}
}

// Whatever the node says or does not say of the transaction's own trace is its failure, between two answers of the
// test call, and it is passed after three rounds; a refused method too, for the others traced by it. What a node says
// of itself passes nothing, however long it lasts.
func TestATransactionIsPassedAfterThreeFailuresBetweenTestCalls(t *testing.T) {
	for name, scenario := range map[string]struct {
		answer any
		// What the wait is called; "": it is passed.
		waits string
		// It says so of its plan, which is not asked again at once.
		limit bool
	}{
		"the tracer's timeout":          {answer: executionTimeout},
		"a node's internal error":       {answer: &fakeRPCError{code: -32603, message: "internal error"}},
		"a busy provider":               {answer: &fakeRPCError{code: -32000, message: "upstream timed out, try again"}},
		"a dropped connection":          {answer: errDropped},
		"an answer cut off":             {answer: io.ErrUnexpectedEOF},
		"a run that ended":              {},
		"HTTP 503":                      {answer: &restrictedStatus{code: http.StatusServiceUnavailable}},
		"an answer too large, in JSON":  {answer: &fakeRPCError{code: -32008, message: "Response size is too large"}},
		"an answer too large to hold":   {answer: fmt.Errorf("read: %w", httpclient.ErrResponseTooLarge)},
		"a transaction not found":       {answer: &fakeRPCError{code: -32000, message: "transaction not found"}},
		"null":                          {answer: json.RawMessage("null")},
		"the struct logger's answer":    {answer: map[string]any{"gas": 21000, "failed": false, "structLogs": []any{}}},
		"a failed root":                 {answer: map[string]any{"type": "CALL", "from": "0x01", "error": "execution timeout"}},
		"lost state":                    {prunedStateAnswers[0], NodeStateUnavailable, false},
		"no such method":                {answer: methodMissing("debug_traceTransaction")},
		"no such method, in words":      {answer: `"debug_traceTransaction" is not available on your plan`},
		"a refused method":              {answer: &restrictedStatus{code: http.StatusForbidden}},
		"HTTP 401":                      {&restrictedStatus{code: http.StatusUnauthorized}, NodeTraceFailed, true},
		"HTTP 429":                      {&restrictedStatus{code: http.StatusTooManyRequests}, NodeTraceFailed, true},
		"HTTP 429 in JSON":              {&fakeRPCError{code: 429, message: "slow down"}, NodeTraceFailed, true},
		"a limit by its code":           {&fakeRPCError{code: -32005, message: "slow down"}, NodeTraceFailed, true},
		"a limit in words":              {&fakeRPCError{code: -32000, message: "daily Request Limit reached"}, NodeTraceFailed, true},
		"a limit in words for a result": {"you are out of credits", NodeTraceFailed, true},
	} {
		t.Run(name, func(t *testing.T) {
			chain := newLoopChain(t, small, callLoop, medium)
			hangs := scenario.answer == nil
			if chain.fails(scenario.answer, callLoop); hangs {
				chain.node = func(asked string) (time.Duration, any) {
					if asked == callLoop.name {
						return time.Hour, nil
					}
					return 0, nil
				}
			}
			asks := func() int {
				return len(slices.DeleteFunc(slices.Clone(chain.traced), func(asked string) bool { return asked != callLoop.name }))
			}
			if scenario.waits != "" {
				chain.waits(50, 50*time.Minute, scenario.waits, "")
				if chain.asked(callLoop) < 4 || scenario.waits == NodeTraceFailed && chain.pauses[len(chain.pauses)-1] != TraceRetryCeiling ||
					scenario.limit != (asks() == chain.asked(callLoop)) {
					t.Fatalf("asked %v, the transaction %d times in all, paused %v", chain.order(), asks(), chain.pauses)
				}
				chain.node = nil
				chain.reads(50, 1, 2, 3)
				return
			}
			held := chain.reads(50, 1, 0, 3)
			round, between := []string{callLoop.name, testCall}, []string{"block 50", testCall}
			first := slices.Concat(between, []string{"small", "medium"}, round)
			if hangs {
				// The first run was not its own.
				first = append(first, round...)
			}
			want := slices.Concat(first, between, round, between, round)
			if !slices.Equal(chain.order(), want) {
				t.Fatalf("asked %v, want %v", chain.order(), want)
			}
			// At once an answer that came at once is asked for nine times more.
			if want := map[bool]int{false: 3 * traceAsks, true: 4}[hangs]; asks() != want || traceAsks != 10 {
				t.Fatalf("the transaction was asked %d times in all, want %d", asks(), want)
			}
			if held < 110*time.Second || held > 3*time.Minute || len(chain.named()) != 1 {
				t.Fatalf("held the scanner %s, warnings %q", held, chain.named())
			}
		})
	}
}

// Where nothing of the block traced, a refused method is the node's own.
func TestARefusedMethodPassesNothingOfABlockThatTracesNothing(t *testing.T) {
	for _, answer := range []any{methodMissing("debug_traceTransaction"), &restrictedStatus{code: http.StatusForbidden}} {
		chain := newLoopChain(t, callLoop)
		chain.fails(answer, callLoop)
		chain.waits(50, 2*time.Hour, NodeTraceFailed, "")
	}
}

// A node that answers its test calls and none of a block's many traces is broken, though it says otherwise: its operator
// has an hour, and a node that traces, in the pause too, keeps everything. An outsider's few hold the block no longer.
func TestABlockOfWhichNothingTracesWaitsAnHour(t *testing.T) {
	for count, least := range map[int]time.Duration{traceNodesOwn - 1: 0, traceNodesOwn: time.Hour} {
		transactions, kept := make([]aloneTransaction, count), make([]int64, count)
		for index := range transactions {
			transactions[index] = aloneTransaction{name: fmt.Sprint("tx ", index), gas: uint64(50_000 + index)}
			kept[index] = int64(index) + 1
		}
		chain := newLoopChain(t, transactions...)
		chain.fails(executionTimeout, transactions...)
		if held := chain.reads(50, make([]int64, count)...); held < least || held > least+5*time.Minute {
			t.Errorf("%d that fail held the scanner %s", count, held)
		}
		if least == 0 {
			continue
		}
		for name, repair := range map[string]func(){"whole": func() { chain.whole[50] = true }, "alone": func() { chain.node = nil }} {
			chain = newLoopChain(t, transactions...)
			chain.fails(executionTimeout, transactions...)
			for started := chain.now; chain.now.Sub(started) < 50*time.Minute; {
				if _, err := chain.run(50); !errors.Is(err, ErrTracingAlone) && !errors.Is(err, ErrTraceBackedOff) &&
					len(chain.pauses) > 1 {
					t.Fatalf("after %s: %v", chain.now.Sub(started), err)
				}
			}
			repair()
			if held := chain.reads(50, kept...); name == "whole" && held > 0 || held > 15*time.Minute || len(chain.named()) != 0 {
				t.Errorf("repaired %s: held %s more, warnings %q", name, held, chain.named())
			}
		}
	}
}

// While the test call goes unanswered it alone is asked, under the growing pause, and no failure is counted or
// forgotten; a node that answers nothing from the first is waited for the same way.
func TestNothingIsAskedOrCountedWhileTheNodeAnswersNoTestCall(t *testing.T) {
	for failures := range 4 {
		for name, says := range map[string]any{"a dropped connection": errDropped, "a limit": &fakeRPCError{code: -32005},
			"null": json.RawMessage("null"), "the struct logger's answer": map[string]any{"structLogs": []any{}},
			"a frame that failed": map[string]any{"type": "CALL", "error": "execution timeout"}} {
			chain := newLoopChain(t, small, callLoop, medium)
			silent := failures == 0
			chain.node = func(asked string) (time.Duration, any) {
				if silent = silent || chain.asked(callLoop) == failures; silent && asked == testCall {
					return 0, says
				}
				if asked == callLoop.name {
					return 0, executionTimeout
				}
				return 0, nil
			}
			chain.runUntilAsked(50, callLoop, failures)
			asked := len(chain.traced)
			chain.pauses = nil
			chain.waits(50, 50*time.Minute, NodeTraceFailed, "")
			others := slices.DeleteFunc(slices.Clone(chain.traced[asked:]), func(asked string) bool { return asked == testCall })
			for index, pause := range chain.pauses[1:] {
				if pause != min(2*chain.pauses[index], TraceRetryCeiling) {
					t.Fatalf("paused %v", chain.pauses)
				}
			}
			if last := chain.pauses[len(chain.pauses)-1]; last != TraceRetryCeiling || failures > 0 && len(others) != 0 ||
				failures == 0 && !slices.Equal(slices.Compact(others), []string{"block 50"}) {
				t.Fatalf("after %d failures, %s: asked %v under %v", failures, name, others, chain.pauses)
			}
			chain.fails(executionTimeout, callLoop)
			if chain.reads(50, 1, 0, 3); chain.asked(callLoop) != 3 {
				t.Fatalf("after %d failures and a silent node: asked %v", failures, chain.order())
			}
		}
	}
}

// A transaction that takes the node down for 90 seconds each time is asked once a round, with the block whole between
// two, and its failure counts once the node is back; so too where only the node's traces go away.
func TestATransactionThatTakesTheNodeDownIsPassed(t *testing.T) {
	for _, whole := range []bool{true, false} {
		chain := newLoopChain(t, small, callLoop, medium)
		var down time.Time
		kills := 0
		chain.node = func(asked string) (time.Duration, any) {
			if chain.clock().Before(down) {
				return 0, errDropped
			}
			if asked == "block 50" || asked == callLoop.name {
				if down, kills = chain.clock().Add(90*time.Second), kills+1; whole {
					chain.down = down
				}
				return 0, errDropped
			}
			return 0, nil
		}
		held := chain.reads(50, 1, 0, 3)
		if t.Logf("held the scanner %s", held); chain.asked(callLoop) != 3 || kills > 7 || held > 20*time.Minute {
			t.Fatalf("the node was taken down %d times, held %s", kills, held)
		}
	}
}

// One answer at any time ends it, the third round's too, and what traced once is never asked again.
func TestOneAnswerOfTheTransactionKeepsItsTransfers(t *testing.T) {
	for failures := 1; failures < 3; failures++ {
		chain := newLoopChain(t, small, callLoop, medium)
		chain.runUntilAsked(50, callLoop, failures)
		chain.fails(executionTimeout, small, medium)
		if chain.reads(50, 1, 2, 3); len(chain.named()) != 0 || chain.asked(callLoop) != failures+1 {
			t.Fatalf("asked %v, warnings %q", chain.order(), chain.named())
		}
	}
}

// A node too slow for heavy traces: the three failures of an honest payout lie 30 and 60 seconds apart, whatever else
// the block holds, and in a new block the depth it waits for comes on top.
func TestAHeavyTransactionIsKeptWhenItsNodeIsSlowForAMinute(t *testing.T) {
	heavy := aloneTransaction{name: "a batch payout", gas: 3_000_000}
	for _, heavier := range []aloneTransaction{medium, {name: "a cheap trace of much gas", gas: 5_000_000}} {
		for name, scenario := range map[string]struct {
			slow time.Duration
			// Its block is the chain's newest, 12 seconds after the one before.
			newest bool
			kept   bool
		}{
			"for 1 minute, behind the head":  {time.Minute, false, true},
			"for 3 minutes, behind the head": {3 * time.Minute, false, false},
			"for 5 minutes, behind the head": {5 * time.Minute, false, false},
			"for 1 minute, in a new block":   {time.Minute, true, true},
			"for 3 minutes, in a new block":  {3 * time.Minute, true, true},
			"for 5 minutes, in a new block":  {5 * time.Minute, true, false},
		} {
			t.Run(name+" beside "+heavier.name, func(t *testing.T) {
				chain := newLoopChain(t, small, heavy, heavier)
				began := chain.now
				if scenario.newest {
					chain.head = func() uint64 { return 50 + uint64(chain.clock().Sub(began)/(12*time.Second)) }
				}
				var failed []time.Duration
				chain.node = func(asked string) (time.Duration, any) {
					since := chain.clock().Sub(began)
					if chain.whole[50] = since >= scenario.slow; chain.whole[50] || asked != "block 50" && asked != heavy.name {
						return 0, nil
					}
					if asked == heavy.name {
						failed = append(failed, since)
					}
					return 2 * time.Second, executionTimeout
				}
				want := []int64{1, 2, 3}
				if !scenario.kept {
					want[1] = 0
				}
				held := chain.reads(50, want...)
				t.Logf("held the scanner %s, the payout failed at %v", held, failed)
				if !scenario.kept && (len(failed) != 3 || failed[1]-failed[0] < 30*time.Second || failed[2]-failed[1] < time.Minute) {
					t.Fatalf("passed after failures at %v", failed)
				}
			})
		}
	}
}

// The node keeps some 128 blocks of state. Once it lost the block's nothing decides, and what failed before is
// forgotten where the test call says so; what it traced stays true of the block and is not asked again.
func TestABlockWhoseStateIsLostKeepsOnlyWhatWasTraced(t *testing.T) {
	for lost, rounds := range map[string]int{testCall: 3, callLoop.name: 1} {
		chain := newLoopChain(t, small, callLoop, medium)
		chain.runUntilAsked(50, callLoop, 2)
		chain.node = func(asked string) (time.Duration, any) {
			if asked == lost {
				return 0, prunedStateAnswers[0]
			}
			return 0, nil
		}
		chain.waits(50, 20*time.Minute, NodeStateUnavailable, "")
		chain.fails(executionTimeout, callLoop)
		asked := chain.asked(callLoop)
		if chain.reads(50, 1, 0, 3); chain.asked(callLoop)-asked != rounds || chain.asked(small) != 1 {
			t.Fatalf("%s lost and back: asked %v", lost, chain.order())
		}
	}
}

// Some of a pool's backends hold no state, or fail every trace, at once or not: a block of 200 is read with everything in it,
// also right after a block that was read without a transaction's transfers.
func TestAPoolWithBrokenBackendsLosesNoTransfer(t *testing.T) {
	internal := &fakeRPCError{code: -32603, message: "internal error"}
	transactions, want := make([]aloneTransaction, 200), make([]int64, 200)
	for index := range transactions {
		transactions[index] = aloneTransaction{name: fmt.Sprint("tx ", index), gas: uint64(50_000 + index)}
		want[index] = int64(index) + 1
	}
	for name, pool := range map[string]struct {
		broken float64
		took   time.Duration
		answer error
	}{
		"a third without state": {1. / 3, 0, prunedStateAnswers[0]}, "a tenth that fails": {0.1, 0, internal},
		"a quarter that fails": {0.25, 0, internal}, "a third that fails": {1. / 3, 0, internal},
		"a third that fails after 1.1 seconds":    {1. / 3, 1100 * time.Millisecond, internal},
		"a third that fails after 5 seconds":      {1. / 3, 5 * time.Second, internal},
		"a third that answers nothing in the run": {1. / 3, time.Hour, internal},
	} {
		seeds := uint64(5)
		if pool.took > 0 {
			seeds = 2
		}
		for seed := range seeds {
			chain := newLoopChain(t, small, callLoop)
			chain.reads(50, 1, 0)
			chain.block(51, "", transactions...)
			// The block traces whole on a well node, which it met neither time before it is read alone.
			chain.whole[51] = pool.took > 0
			random, whole := rand.New(rand.NewPCG(seed, 1)), 0
			chain.node = func(asked string) (time.Duration, any) {
				if asked == "block 51" {
					whole++
				}
				if random.Float64() < pool.broken || asked == "block 51" && whole < 3 {
					return pool.took, pool.answer
				}
				return 0, nil
			}
			held := chain.reads(51, want...)
			// A slow failure of the test call pauses the block, so such a pool costs time and no transfer.
			longest := 10 * time.Minute
			if pool.took > 0 {
				longest = 2 * time.Hour
			}
			if t.Logf("%s, %d: held the scanner %s", name, seed, held); held > longest {
				t.Error("too long")
			}
		}
	}
}

// A third of a pool's backends holds no state: their answers put off no round of the transactions none traces.
func TestABackendWithoutStateForgetsNoFailure(t *testing.T) {
	transactions, want := []aloneTransaction{small, medium}, []int64{1, 2}
	for index := range 20 {
		transactions = append(transactions, aloneTransaction{name: fmt.Sprint("loop ", index), gas: 1_000_000})
		want = append(want, 0)
	}
	chain := newLoopChain(t, transactions...)
	random := rand.New(rand.NewPCG(1, 1))
	chain.node = func(asked string) (time.Duration, any) {
		if random.Float64() < 1./3 {
			return 0, prunedStateAnswers[0]
		}
		if strings.HasPrefix(asked, "loop") {
			return 300 * time.Millisecond, executionTimeout
		}
		return 0, nil
	}
	if held := chain.reads(50, want...); held > 10*time.Minute {
		t.Fatalf("held the scanner %s", held)
	}
}

// An outsider's blocks under the live scanner at the head of a chain, its node with that many blocks of state.
type attack struct {
	blockTime            time.Duration
	confirmations, state uint64
	// A block's transactions, and those no node traces in each every-th of the first blocks.
	ordinary, loops, every, attacked int
}

// How long after the first block the last was read, or the attacked block at which the node had no state any more.
func (a attack) run(t *testing.T) (took time.Duration, stoppedAt int) {
	t.Helper()
	chain := newAloneChain(t)
	if chain.count = a.confirmations; a.blockTime < time.Second {
		chain.cycle = 3 * time.Second
	}
	began := chain.now
	chain.head = func() uint64 { return 100 + uint64(chain.clock().Sub(began)/a.blockTime) }
	last := uint64(100 + a.attacked*a.every)
	for number := uint64(100); number <= last; number++ {
		var transactions []aloneTransaction
		for index := range a.ordinary {
			transactions = append(transactions, aloneTransaction{name: fmt.Sprint(number, " ", index), gas: uint64(21_000 + index*1000)})
		}
		if chain.whole[number] = number == last || (number-100)%uint64(a.every) != 0; !chain.whole[number] {
			for index := range a.loops {
				transactions = append(transactions, aloneTransaction{name: fmt.Sprint("loop ", number, " ", index), gas: 1_000_000})
			}
		}
		chain.block(number, "", transactions...)
	}
	chain.node = func(asked string) (time.Duration, any) {
		if chain.reading+a.state < chain.head() {
			return 70 * time.Millisecond, prunedStateAnswers[0]
		}
		if strings.HasPrefix(asked, "loop") || strings.HasPrefix(asked, "block") && !chain.whole[chain.reading] {
			return 5 * time.Second, executionTimeout
		}
		return 70 * time.Millisecond, nil
	}
	for next := uint64(100); next <= last; {
		if chain.head() < next {
			chain.now = chain.now.Add(chain.cycle)
			continue
		}
		read, err := chain.runTo(next, min(last, chain.head()))
		next += uint64(len(read))
		var failure *scan.ReadFailure
		if errors.As(err, &failure) && failure.Reason == NodeStateUnavailable {
			return chain.now.Sub(began), (int(next)-100)/a.every + 1
		}
		if chain.now.Sub(began) > 7*24*time.Hour {
			t.Fatalf("%+v: block %d is not read in a week: %v", a, next, err)
		}
	}
	return chain.now.Sub(began), 0
}

// What an outsider's blocks cost: no block stops the scanner but by its age, once a full node no longer keeps its state,
// and an archive node reads them all. The docs name these numbers.
func TestAnOutsidersBlocksHoldTheScannerNoLongerThanTheDocsSay(t *testing.T) {
	const second, archive = time.Second, 1 << 40
	for name, scenario := range map[string]struct {
		attack
		// The attacked block at which a full node lost the state; 0: all are read, in no more than so long.
		stopsAt int
		took    time.Duration
	}{
		"nine in a row on a chain with nothing else":   {attack{12 * second, 64, 128, 0, 1, 1, 9}, 0, 22 * time.Minute},
		"Ethereum, every block, a full node":           {attack{12 * second, 64, 128, 200, 1, 1, 12}, 11, 0},
		"Ethereum, every second block, a full node":    {attack{12 * second, 64, 128, 200, 1, 2, 13}, 12, 0},
		"Ethereum, every block, an archive node":       {attack{12 * second, 64, archive, 200, 1, 1, 15}, 0, 41 * time.Minute},
		"Ethereum, every second block, an archive":     {attack{12 * second, 64, archive, 200, 1, 2, 15}, 0, 41 * time.Minute},
		"Ethereum, 20 in one block, a full node":       {attack{12 * second, 64, 128, 200, 20, 1, 1}, 0, 15 * time.Minute},
		"Ethereum, 40 in one block, a full node":       {attack{12 * second, 64, 128, 200, 40, 1, 1}, 0, 25 * time.Minute},
		"a block every 2 seconds, one, a full node":    {attack{2 * second, 64, 128, 100, 1, 1, 1}, 0, 3 * time.Minute},
		"a block every 2 seconds, two, a full node":    {attack{2 * second, 64, 128, 100, 1, 1, 2}, 2, 0},
		"a block every 0.75 seconds, one, a full node": {attack{750 * time.Millisecond, 12, 128, 50, 1, 1, 1}, 1, 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			took, stoppedAt := scenario.run(t)
			t.Logf("%s, stopped at %d", took, stoppedAt)
			if stoppedAt != scenario.stopsAt || stoppedAt == 0 && took > scenario.took {
				t.Fatalf("stopped at attacked block %d after %s, want %d and %s", stoppedAt, took, scenario.stopsAt, scenario.took)
			}
		})
	}
}

// Transactions near the node's timeout, or longer than half a run. The one a run's end cuts is asked first in the next,
// with nearly the whole run to itself, so what a node still traces inside a run is never lost and what it does not is
// passed, on a node slow to answer the test call too.
func TestTransactionsNearTheNodesTimeout(t *testing.T) {
	for name, scenario := range map[string]struct {
		first, step time.Duration
		// When the node gives up, how many of the twelve it never traces, and what a test call takes.
		timeout time.Duration
		lost    int
		call    time.Duration
	}{
		"3 seconds each":                    {3 * time.Second, 0, time.Hour, 0, 50 * time.Millisecond},
		"4.9 seconds each":                  {4900 * time.Millisecond, 0, time.Hour, 0, 50 * time.Millisecond},
		"7.8 seconds each":                  {7800 * time.Millisecond, 0, time.Hour, 0, 50 * time.Millisecond},
		"4.6 to 5.7 seconds, 5 at the most": {4600 * time.Millisecond, 100 * time.Millisecond, 5 * time.Second, 8, 50 * time.Millisecond},
		"no answer inside a run":            {time.Hour, 0, time.Hour, 12, 1500 * time.Millisecond},
	} {
		t.Run(name, func(t *testing.T) {
			chain := newAloneChain(t)
			transactions, want, takes := []aloneTransaction{small}, []int64{1}, map[string]time.Duration{testCall: scenario.call}
			for index := range 12 {
				heavy := aloneTransaction{name: fmt.Sprint("heavy ", index), gas: uint64(1_000_000 + index)}
				takes[heavy.name] = scenario.first + time.Duration(index)*scenario.step
				transactions, want = append(transactions, heavy), append(want, int64(index)+2)
				if index >= 12-scenario.lost {
					want[index+1] = 0
				}
			}
			chain.block(50, "", transactions...)
			chain.node = func(asked string) (time.Duration, any) {
				if takes[asked] >= scenario.timeout {
					return scenario.timeout, executionTimeout
				}
				return takes[asked], nil
			}
			held := chain.reads(50, want...)
			if t.Logf("held the scanner %s", held); held > 10*time.Minute {
				t.Fatalf("held the scanner %s", held)
			}
		})
	}
}

// An honest payout is never failed by a run it did not have to itself: not where a cheaper transaction spends the first
// seconds of each run, nor while a test call takes most of one.
func TestAPayoutIsNotFailedByARunItShares(t *testing.T) {
	payout := aloneTransaction{name: "a batch payout", gas: 3_000_000}
	for name, takes := range map[string]map[string]time.Duration{
		"with a failing transaction": {small.name: 2 * time.Second, payout.name: 7 * time.Second},
		"with a slow test call":      {testCall: 4500 * time.Millisecond, payout.name: 3600 * time.Millisecond},
	} {
		t.Run(name, func(t *testing.T) {
			chain := newLoopChain(t, small, payout)
			began := chain.now
			chain.node = func(asked string) (time.Duration, any) {
				if asked == small.name {
					return takes[asked], executionTimeout
				}
				if asked == testCall && chain.now.Sub(began) > 10*time.Minute {
					return 0, nil
				}
				return takes[asked], nil
			}
			chain.reads(50, 0, 2)
		})
	}
}

// Asked by its hash, a transaction is traced on whichever fork a pool's backend holds: the block alone is asked until
// 12 blocks lie above it, or the network's own confirmations where they are fewer. That ends the pause then running.
func TestTransactionsAreTracedAloneOnlyInABuriedBlock(t *testing.T) {
	for confirmations, above := range map[uint64]int{3: 2, 12: 11, 64: 12} {
		chain := newLoopChain(t, small, callLoop)
		chain.count = confirmations
		began := chain.now
		chain.head = func() uint64 { return 50 + uint64(chain.clock().Sub(began)/(12*time.Second)) }
		for buried := began.Add(time.Duration(above) * 12 * time.Second); chain.asked(small) == 0; {
			at := chain.now
			_, err := chain.run(50)
			requireReadFailure(t, err, NodeTraceFailed)
			if asked := chain.asked(small) > 0; asked != !at.Before(buried) {
				t.Fatalf("%d confirmations: a transaction asked is %t %s after its block", confirmations, asked, at.Sub(began))
			}
		}
		chain.reads(50, 1, 0)
	}
}

// Nothing is carried from one block to another: not over a restart, a reorg, an empty block, or right after a block
// that was passed. A prefetch asks no trace before the step's own answered.
func TestAnotherBlockOrProcessBeginsAgain(t *testing.T) {
	prefetched := func(chain *aloneChain, number uint64) error {
		chain.reading = number
		_, err := chain.source.Block(httpclient.WithBackgroundPriority(context.Background()), number)
		return err
	}
	chain := newLoopChain(t, small, callLoop, medium)
	chain.runUntilAsked(50, callLoop, 2)
	chain.restart(chain)
	if err := prefetched(chain, 50); !errors.Is(err, errTraceLeftToTheStep) {
		t.Fatalf("a new process's prefetch: %v; want the trace left to the step", err)
	}
	if chain.reads(50, 1, 0, 3); chain.asked(callLoop) != 2+3 || chain.asked(small) != 2 {
		t.Fatalf("after a restart asked %v", chain.order())
	}

	// A reorg brings the same transactions, which move something else in the new block.
	chain = newLoopChain(t, small, callLoop, medium)
	chain.runUntilAsked(50, callLoop, 2)
	chain.block(50, "new", medium, callLoop, small)
	if chain.reads(50, 1, 0, 3); chain.asked(callLoop) != 2+3 {
		t.Fatalf("the old block's failures counted: asked %v", chain.order())
	}
	// An empty block in its place drops what was kept: the old block, back again, is asked whole and traces.
	chain.block(50, "empty")
	chain.reads(50)
	chain.block(50, "new", medium, callLoop, small)
	chain.whole[50] = true
	chain.reads(50, 1, 2, 3)

	chain = newLoopChain(t, small, callLoop)
	again := aloneTransaction{name: "the loop again", gas: 16_000_000}
	chain.block(51, "", again)
	chain.block(52, "", medium)
	chain.whole[52] = true
	chain.fails(executionTimeout, callLoop, again)
	chain.reads(50, 1, 0)
	if err := prefetched(chain, 51); !errors.Is(err, errTraceLeftToTheStep) {
		t.Fatalf("a prefetch after a block read alone: %v; want a miss", err)
	}
	if held := chain.reads(51, 0); chain.asked(again) != 3 || held < 110*time.Second {
		t.Fatalf("asked %d times over %s; want three rounds like any block", chain.asked(again), held)
	}
	chain.reads(52, 1)
	if err := prefetched(chain, 52); err != nil {
		t.Fatalf("a prefetch after a whole trace answered: %v", err)
	}
}

// A block is read without some transactions' internal transfers once they are on record, in the block's order, and one
// whose transfers were stored before a reorg gets those back; neither is decided while the database is away.
func TestWhatIsPassedIsRecordedOrReadBack(t *testing.T) {
	cheaper := aloneTransaction{name: "a cheaper loop", gas: 60_000}
	for _, stored := range [][]InternalTransfer{nil, {{TracePath: "0", From: "0x6000000000000000000000000000000000000006",
		To: aloneWallet, ValueAtomic: "42"}}} {
		chain := newLoopChain(t, small, callLoop, cheaper)
		chain.fails(executionTimeout, callLoop, cheaper)
		chain.stored, chain.storeAway, chain.recAway = stored, errAway, errAway
		for _, away := range []*error{&chain.storeAway, &chain.recAway} {
			var err error
			for range 100 {
				if _, err = chain.run(50); !errors.Is(err, ErrTraceBackedOff) && !errors.Is(err, ErrTracingAlone) &&
					len(chain.order()) > 10 {
					break
				}
			}
			if !errors.Is(err, errAway) || len(chain.named()) != 0 {
				t.Fatalf("while the database is away: %v, warnings %q", err, chain.named())
			}
			*away = nil
		}
		want, lost := int64(0), []string{callLoop.hash().Hex(), cheaper.hash().Hex()}
		if stored != nil {
			want, lost = 42, lost[1:]
		}
		chain.reads(50, 1, want, 0)
		if record := fmt.Sprint(50, " ", chain.blocks[50].hash.Hex(), " ", lost); !slices.Equal(chain.recorded, []string{record}) ||
			len(chain.named()) != 1 {
			t.Fatalf("recorded %q, want %q; warnings %q", chain.recorded, record, chain.named())
		}
	}
}

// A plan may lack the test call. The first transaction that traced stands in for it; a block with none waits, and says
// which method is missing.
func TestAPlanWithoutTheTestCall(t *testing.T) {
	plan := func(transactions ...aloneTransaction) *aloneChain {
		chain := newLoopChain(t, transactions...)
		chain.refuses = func(method string) error {
			if method == "debug_traceCall" {
				return methodMissing(method)
			}
			return nil
		}
		return chain
	}
	chain := plan(callLoop, medium, small)
	held := chain.reads(50, 0, 2, 3)
	round := []string{callLoop.name, testCall, "small"}
	between := []string{"block 50", testCall, "small"}
	want := slices.Concat(between, []string{"medium"}, round, between, round, between, round)
	if !slices.Equal(chain.order(), want) || held > 3*time.Minute || len(chain.named()) != 1 {
		t.Fatalf("held %s, asked %v, want %v; warnings %q", held, chain.order(), want, chain.named())
	}

	// The one that stood in fails now, and the node may be down.
	chain = plan(callLoop, small)
	chain.runUntilAsked(50, callLoop, 1)
	chain.fails(executionTimeout, callLoop, small)
	if chain.waits(50, 2*time.Hour, NodeTraceFailed, ""); chain.asked(callLoop) != 1 {
		t.Fatalf("asked %v", chain.order())
	}

	// Nothing traces. The first that does shows the node is well, and only what fails after it counts.
	chain = plan(small, callLoop)
	chain.fails(executionTimeout, small, callLoop)
	chain.waits(50, 2*time.Hour, NodeTraceFailed, "the method debug_traceCall does not exist")
	if chain.pauses[len(chain.pauses)-1] != TraceRetryCeiling {
		t.Fatalf("paused %v", chain.pauses)
	}
	asked := chain.asked(small)
	chain.fails(executionTimeout, small)
	if chain.reads(50, 0, 2); chain.asked(small)-asked < 3+1 {
		t.Fatalf("passed after %d failures, the first before the node traced anything", chain.asked(small)-asked)
	}
}

// trace_block's networks are asked with trace_transaction and trace_call. One with no method yet, or moved to a node
// that lacks the recorded one, turns to the node's own, and the block's transfers are named by one method alone.
func TestATransactionIsTracedAloneByTheNodesOwnMethod(t *testing.T) {
	for name, scenario := range map[string]struct {
		method string
		// How many traces its first node answers with debug_ methods.
		debug int
	}{
		"read with trace_block":         {method: "trace_block"},
		"with no method yet":            {},
		"with no method yet, on geth":   {debug: math.MaxInt},
		"moved from a debug_ node":      {method: "debug_traceBlockByNumber"},
		"moved while the block is read": {method: "debug_traceBlockByNumber", debug: 6},
	} {
		t.Run(name, func(t *testing.T) {
			chain := newLoopChain(t, medium, small, callLoop)
			chain.refuses = func(method string) error {
				if debug := strings.HasPrefix(method, "debug_"); debug == (len(chain.traced) > scenario.debug) {
					return methodMissing(method)
				}
				return nil
			}
			chain.method = scenario.method
			chain.restart(chain)
			chain.reads(50, 1, 2, 0)
			want := "trace_block"
			if scenario.debug == math.MaxInt {
				want = "debug_traceBlockByNumber"
			}
			// The test call is the same method's: no transaction stands in for it.
			if scenario.debug != 6 && chain.asked(small) != 1 {
				t.Fatalf("asked %v", chain.order())
			}
			envelope, err := chain.source.Block(context.Background(), 50)
			if err != nil || envelope.Metadata[TraceMethodKey] != want {
				t.Fatalf("the block records %v, %v; want the method it was read with", envelope.Metadata, err)
			}
		})
	}
}

// The same over HTTP through the node client the scanner runs on, whatever shape the failure comes in.
func TestTheNodeClientTellsATransactionsFailureFromALimit(t *testing.T) {
	failure := `{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"execution timeout"}}`
	writes := func(status int, answer string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, answer)
		}
	}
	erigon := writes(200, `{"jsonrpc":"2.0","id":1,"result":null,"error":{"code":-32000,"message":"missing trie node"}}`)
	for name, scenario := range map[string]struct {
		answer http.HandlerFunc
		waits  string
		// To the test call, and not to the transaction's trace.
		test bool
	}{
		"the tracer's timeout":       {answer: writes(200, failure)},
		"erigon's, after a null":     {answer: writes(200, strings.Replace(failure, `"error"`, `"result":null,"error"`, 1))},
		"erigon's lost state":        {erigon, NodeStateUnavailable, false},
		"erigon's, of the test call": {erigon, NodeStateUnavailable, true},
		"null":                       {answer: writes(200, `{"jsonrpc":"2.0","id":1,"result":null}`)},
		"HTTP 504":                   {answer: writes(http.StatusGatewayTimeout, "")},
		"a connection cut":           {answer: func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }},
		"a connection cut mid-way": {answer: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"type":"CALL","calls":[`)
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		}},
		"HTTP 429 with the tracer's words": {writes(http.StatusTooManyRequests, failure), NodeTraceFailed, false},
	} {
		t.Run(name, func(t *testing.T) {
			chain := newLoopChain(t, small, callLoop)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var call struct {
					ID     json.RawMessage `json:"id"`
					Method string          `json:"method"`
					Params []any           `json:"params"`
				}
				if json.NewDecoder(r.Body).Decode(&call) != nil {
					// The heads' batch, which this node refuses.
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				if scenario.test && call.Method == "debug_traceCall" ||
					!scenario.test && call.Method == "debug_traceTransaction" && call.Params[0] == callLoop.hash().Hex() {
					scenario.answer(w, r)
					return
				}
				answer := map[string]any{"jsonrpc": "2.0", "id": call.ID}
				if call.Method == "eth_getBlockByNumber" && call.Params[0] == "latest" {
					answer["result"] = &types.Header{Number: big.NewInt(1000), Difficulty: new(big.Int)}
				} else if result, err := chain.answer(call.Method, call.Params); err != nil {
					answer["error"] = map[string]any{"code": -32000, "message": err.Error()}
				} else {
					answer["result"] = result
				}
				_ = json.NewEncoder(w).Encode(answer)
			}))
			defer server.Close()
			client, err := ethclient.NewRestrictedEthereumClient(server.URL, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			chain.restart(client)
			if scenario.waits != "" {
				chain.waits(50, time.Hour, scenario.waits, "")
				return
			}
			if chain.reads(50, 1, 0); len(chain.named()) != 1 {
				t.Fatalf("warnings %q", chain.named())
			}
		})
	}
}
