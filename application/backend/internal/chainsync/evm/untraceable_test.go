package evm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"reflect"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/scan"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

// Block 50 of the raw fixture with a second transaction, the one no node traces: a contract that loops calls
// passing its memory, which the call tracer copies frame by frame.
func untraceableFixture(t *testing.T) (rpcSourceFixture, *rawFakeRPC, common.Hash) {
	t.Helper()
	fixture := newRPCSourceFixture(t)
	rpc := rawFixtureRPC(t, fixture)
	var block map[string]any
	if err := json.Unmarshal(rpc.results["eth_getBlockByNumber 0x32"], &block); err != nil {
		t.Fatal(err)
	}
	untraceable := crypto.Keccak256Hash([]byte("untraceable"))
	block["transactions"] = append(block["transactions"].([]any), map[string]any{
		"hash": untraceable, "from": common.HexToAddress("0x5000000000000000000000000000000000000005"),
		"to": common.HexToAddress("0x6000000000000000000000000000000000000006"), "value": "0x0", "input": "0x",
		"type": "0x2", "gasPrice": "0xa", "chainId": (*hexutil.Big)(fixture.chainID), "blockHash": fixture.block.Hash(),
		"blockNumber": "0x32", "transactionIndex": "0x1",
	})
	rpc.set(t, "eth_getBlockByNumber 0x32", block)
	second := &types.Receipt{
		Type: types.DynamicFeeTxType, Status: types.ReceiptStatusSuccessful, GasUsed: 16_000_000,
		EffectiveGasPrice: big.NewInt(10), TxHash: untraceable, BlockHash: fixture.block.Hash(),
		BlockNumber: big.NewInt(50), TransactionIndex: 1, Logs: []*types.Log{},
	}
	rpc.set(t, "eth_getBlockReceipts "+fixture.block.Hash().Hex(), []*types.Receipt{fixture.receipt, second})
	return fixture, rpc, untraceable
}

// The node takes the trace and never answers inside the caller's time, as a node streaming gigabytes does.
type stallingTrace struct{ *rawFakeRPC }

func (s stallingTrace) CallContext(ctx context.Context, result any, method string, args ...any) error {
	if method == "debug_traceBlockByNumber" {
		<-ctx.Done()
		return ctx.Err()
	}
	return s.rawFakeRPC.CallContext(ctx, result, method, args...)
}

// R25-SCALE-1: once the block and its receipts are read, a trace the node does not finish is named, so its door can
// find it; before, each of these was read_block_failed.
func TestATraceTheNodeDoesNotFinishIsNamed(t *testing.T) {
	executionTimeout := &fakeRPCError{code: -32000, message: "execution timeout"}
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

func passFor(fixture rpcSourceFixture, untraceable common.Hash, moved []InternalTransfer) *UntraceablePass {
	return &UntraceablePass{
		BlockHash: fixture.block.Hash().Hex(), TraceMethod: "debug_traceBlockByNumber",
		Transactions: []PassedTransaction{
			{Hash: fixture.tx.Hash().Hex(), Transfers: moved},
			{Hash: untraceable.Hex(), Failure: "debug_traceTransaction: execution timeout"},
		},
	}
}

// The scanner never traces a passed block again, so a transaction that kills its node is asked no more.
func TestAPassedBlockIsReadFromItsPassAndNeverTraced(t *testing.T) {
	fixture, rpc, untraceable := untraceableFixture(t)
	rpc.errs["debug_traceBlockByNumber 0x32"] = &fakeRPCError{code: -32000, message: "execution timeout"}
	source := configuredSource(t, rpc, withChain(RPCSourceConfig{}, fixture.chainID, "debug_traceBlockByNumber"))
	moved := []InternalTransfer{{TracePath: "0", From: strings.ToLower(fixture.to.Hex()),
		To: "0x4000000000000000000000000000000000000004", ValueAtomic: "42"}}

	source.PassUntraceable(passFor(fixture, untraceable, moved))
	envelope, err := source.Block(context.Background(), 50)
	if err != nil || len(envelope.Observations) != 2 ||
		!reflect.DeepEqual(envelope.Observations[0].InternalTransfers, moved) ||
		envelope.Observations[1].InternalTransfers != nil || envelope.Metadata[TraceMethodKey] != "debug_traceBlockByNumber" {
		t.Fatalf("passed block = %#v, %v; want the pass's transfers and the untraced one's none", envelope, err)
	}
	if rpc.count("debug_traceBlockByNumber") != 0 {
		t.Fatalf("calls %v: a passed block was traced", rpc.calls)
	}

	other := passFor(fixture, untraceable, moved)
	other.BlockHash = common.HexToHash("0xbeef").Hex()
	for name, pass := range map[string]*UntraceablePass{"a pass for another block": other, "no pass": nil} {
		source.PassUntraceable(pass)
		before := rpc.count("debug_traceBlockByNumber")
		if _, err := source.Block(context.Background(), 50); rpc.count("debug_traceBlockByNumber") != before+1 {
			t.Fatalf("%s: %v, calls %v; want the block traced, as any other", name, err, rpc.calls)
		} else {
			requireReadFailure(t, err, NodeTraceFailed)
		}
	}

	reverted := *fixture.receipt
	reverted.Status = types.ReceiptStatusFailed
	for name, broken := range map[string]func(*UntraceablePass){
		"a transaction missing":        func(p *UntraceablePass) { p.Transactions = p.Transactions[:1] },
		"another transaction":          func(p *UntraceablePass) { p.Transactions[1].Hash = common.HexToHash("0x1").Hex() },
		"a transfer in the untraced":   func(p *UntraceablePass) { p.Transactions[1].Transfers = moved },
		"an unknown trace method":      func(p *UntraceablePass) { p.TraceMethod = "" },
		"a transfer in a reverted one": nil,
	} {
		t.Run(name, func(t *testing.T) {
			pass := passFor(fixture, untraceable, moved)
			if broken != nil {
				broken(pass)
			} else {
				defer rpc.set(t, "eth_getBlockReceipts "+fixture.block.Hash().Hex(), rpc.results["eth_getBlockReceipts "+
					fixture.block.Hash().Hex()])
				var receipts []*types.Receipt
				if err := json.Unmarshal(rpc.results["eth_getBlockReceipts "+fixture.block.Hash().Hex()], &receipts); err != nil {
					t.Fatal(err)
				}
				receipts[0] = &reverted
				rpc.set(t, "eth_getBlockReceipts "+fixture.block.Hash().Hex(), receipts)
			}
			source.PassUntraceable(pass)
			before := rpc.count("debug_traceBlockByNumber")
			_, err := source.Block(context.Background(), 50)
			var named *scan.ReadFailure
			if err == nil || errors.As(err, &named) || !strings.Contains(err.Error(), "untraceable pass") ||
				rpc.count("debug_traceBlockByNumber") != before {
				t.Fatalf("error = %v, calls %v; want the pass refused, the block neither read nor traced", err, rpc.calls)
			}
		})
	}
}

// What the door stores is what the scanner reads: every other transaction traced alone, the untraced one's own trace
// failing, asked last.
func TestEachTransactionIsTracedAloneAndTheUntracedMustFail(t *testing.T) {
	fixture, rpc, untraceable := untraceableFixture(t)
	callTracer, parity, want := syntheticTraces(fixture)
	root := callTracer[0].(map[string]any)["result"]
	rpc.set(t, "debug_traceTransaction "+fixture.tx.Hash().Hex(), root)
	rpc.errs["debug_traceTransaction "+untraceable.Hex()] = &fakeRPCError{code: -32000, message: "execution timeout"}
	source := configuredSource(t, rpc, withChain(RPCSourceConfig{}, fixture.chainID, "debug_traceBlockByNumber"))
	var asked []string
	try := func(ctx context.Context, untraced bool, trace func(context.Context) error) error {
		asked = append(asked, map[bool]string{false: "traced", true: "untraced"}[untraced])
		return trace(ctx)
	}

	envelope, pass, err := source.TraceEachTransaction(context.Background(), 50, []common.Hash{untraceable}, try)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(asked, []string{"traced", "untraced"}) || len(pass.Transactions) != 2 ||
		!reflect.DeepEqual(pass.Transactions[0].Transfers, want) || pass.Transactions[0].Failure != "" ||
		pass.Transactions[1].Hash != untraceable.Hex() || pass.Transactions[1].Transfers != nil ||
		!strings.Contains(pass.Transactions[1].Failure, "execution timeout") ||
		!reflect.DeepEqual(envelope.Observations[0].InternalTransfers, want) ||
		pass.BlockHash != fixture.block.Hash().Hex() || pass.TraceMethod != "debug_traceBlockByNumber" {
		t.Fatalf("asked %v, pass %#v, envelope %#v", asked, pass, envelope.Observations)
	}
	stored, err := json.Marshal(pass)
	if err != nil {
		t.Fatal(err)
	}
	var read UntraceablePass
	if err := json.Unmarshal(stored, &read); err != nil {
		t.Fatal(err)
	}
	source.PassUntraceable(&read)
	if passed, err := source.Block(context.Background(), 50); err != nil ||
		!reflect.DeepEqual(passed.Observations, envelope.Observations) {
		t.Fatalf("the stored pass reads %#v, %v; the door read %#v", passed.Observations, err, envelope.Observations)
	}

	for name, scenario := range map[string]struct {
		prepare  func()
		untraced []common.Hash
		names    string
	}{
		"the untraced one traces alone": {
			prepare:  func() { delete(rpc.errs, "debug_traceTransaction "+untraceable.Hex()) },
			untraced: []common.Hash{untraceable}, names: "traces alone",
		},
		"another one does not trace": {
			untraced: nil, names: "trace transaction 1 " + untraceable.Hex(),
		},
		"one not in the block": {
			untraced: []common.Hash{untraceable, common.HexToHash("0xabc")}, names: "does not hold every transaction",
		},
		// A missing or refused method says nothing of the transaction.
		"the untraced one refused, not failed": {
			prepare: func() {
				rpc.errs["debug_traceTransaction "+untraceable.Hex()] = methodMissing("debug_traceTransaction")
			},
			untraced: []common.Hash{untraceable}, names: "the node refuses debug_traceTransaction for transaction 1",
		},
	} {
		t.Run(name, func(t *testing.T) {
			saved := rpc.errs["debug_traceTransaction "+untraceable.Hex()]
			rpc.set(t, "debug_traceTransaction "+untraceable.Hex(), root)
			defer func() { rpc.errs["debug_traceTransaction "+untraceable.Hex()] = saved }()
			if scenario.prepare != nil {
				scenario.prepare()
			}
			_, _, err := source.TraceEachTransaction(context.Background(), 50, scenario.untraced, try)
			if err == nil || !strings.Contains(err.Error(), scenario.names) {
				t.Fatalf("error = %v, want %q", err, scenario.names)
			}
		})
	}

	t.Run("a network read with trace_block traces each with trace_transaction", func(t *testing.T) {
		rpc.set(t, "trace_transaction "+fixture.tx.Hash().Hex(), parity)
		rpc.set(t, "trace_transaction "+untraceable.Hex(), []any{map[string]any{
			"type": "call", "action": map[string]any{"callType": "call", "from": "0x5000000000000000000000000000000000000005",
				"to": "0x6000000000000000000000000000000000000006", "value": "0x0"},
			"traceAddress": []int{}, "transactionHash": untraceable, "transactionPosition": 1,
		}})
		parityTraced := configuredSource(t, rpc, withChain(RPCSourceConfig{}, fixture.chainID, "trace_block"))
		_, pass, err := parityTraced.TraceEachTransaction(context.Background(), 50, nil, try)
		if err != nil || pass.TraceMethod != "trace_block" || !reflect.DeepEqual(pass.Transactions[0].Transfers, want) ||
			pass.Transactions[1].Transfers != nil {
			t.Fatalf("pass %#v, %v; want each transaction traced alone by trace_transaction", pass, err)
		}
		// Another transaction's traces in the answer are not this one's.
		rpc.set(t, "trace_transaction "+untraceable.Hex(), parity)
		if _, _, err := parityTraced.TraceEachTransaction(context.Background(), 50, nil, try); err == nil ||
			!strings.Contains(err.Error(), "not in the block") {
			t.Fatalf("error = %v, want another transaction's traces refused", err)
		}
	})

	t.Run("a network with no method recorded is read with trace_transaction where debug_ is missing", func(t *testing.T) {
		missing := methodMissing("debug_traceTransaction")
		rpc.errs["debug_traceTransaction "+fixture.tx.Hash().Hex()] = missing
		rpc.errs["debug_traceTransaction "+untraceable.Hex()] = missing
		rpc.set(t, "trace_transaction "+fixture.tx.Hash().Hex(), parity)
		long := strings.Repeat("execution timeout ", 40)
		rpc.errs["trace_transaction "+untraceable.Hex()] = &fakeRPCError{code: -32000, message: long}
		unknown := configuredSource(t, rpc, withChain(RPCSourceConfig{}, fixture.chainID, ""))
		_, pass, err := unknown.TraceEachTransaction(context.Background(), 50, []common.Hash{untraceable}, try)
		if err != nil || pass.TraceMethod != "trace_block" || !reflect.DeepEqual(pass.Transactions[0].Transfers, want) ||
			!strings.HasPrefix(pass.Transactions[1].Failure, "trace_transaction: execution timeout") ||
			len(pass.Transactions[1].Failure) > 303 {
			t.Fatalf("pass %#v, %v; want trace_transaction found and the failure kept short", pass, err)
		}
	})
}
