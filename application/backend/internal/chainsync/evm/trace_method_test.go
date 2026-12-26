package evm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

func configuredSource(t *testing.T, rpc RPC, config RPCSourceConfig) *RPCSource {
	t.Helper()
	config.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	source, err := NewRPCSource(rpc, config)
	if err != nil {
		t.Fatal(err)
	}
	return source
}

// Block 50 as an honest empty block: no transactions under the empty root.
func emptyBlock50(t *testing.T, rpc *rawFakeRPC, fixture rpcSourceFixture) {
	t.Helper()
	header := types.CopyHeader(fixture.header)
	header.TxHash, header.ReceiptHash = types.EmptyTxsHash, types.EmptyReceiptsHash
	encoded, err := json.Marshal(header)
	if err != nil {
		t.Fatal(err)
	}
	var block map[string]any
	if err := json.Unmarshal(encoded, &block); err != nil {
		t.Fatal(err)
	}
	block["hash"], block["transactions"], block["uncles"] = header.Hash(), []any{}, []any{}
	rpc.set(t, "eth_getBlockByNumber 0x32", block)
	rpc.set(t, "eth_getBlockReceipts "+header.Hash().Hex(), []any{})
}

func traceMethodOf(t *testing.T, source *RPCSource) string {
	t.Helper()
	envelope, err := source.Block(context.Background(), 50)
	if err != nil {
		t.Fatalf("read block 50: %v", err)
	}
	method, _ := envelope.Metadata[TraceMethodKey].(string)
	return method
}

// A block names the method its keys came from; an empty one, the method in force.
func TestEachBlockRecordsTheTraceMethodItWasReadWith(t *testing.T) {
	for _, method := range []string{"debug_traceBlockByNumber", "trace_block"} {
		t.Run(method, func(t *testing.T) {
			fixture := newRPCSourceFixture(t)
			rpc := rawFixtureRPC(t, fixture)
			callTracer, parity, _ := syntheticTraces(fixture)
			if method == "trace_block" {
				rpc.set(t, "trace_block 0x32", parity)
			} else {
				rpc.set(t, "debug_traceBlockByNumber 0x32", callTracer)
			}
			source := configuredSource(t, rpc, RPCSourceConfig{ChainID: fixture.chainID})
			if got := traceMethodOf(t, source); got != method {
				t.Fatalf("block read with %s records %q", method, got)
			}
			emptyBlock50(t, rpc, fixture)
			if got := traceMethodOf(t, source); got != method {
				t.Fatalf("an empty block after %s records %q", method, got)
			}
		})
	}
	t.Run("a node with neither records none", func(t *testing.T) {
		fixture := newRPCSourceFixture(t)
		source := configuredSource(t, rawFixtureRPC(t, fixture), RPCSourceConfig{ChainID: fixture.chainID})
		if got := traceMethodOf(t, source); got != "" {
			t.Fatalf("a block read without traces records %q", got)
		}
	})
}

// Keys differ between the methods, so a restart reads with the recorded one though the node answers both.
func TestARestartKeepsTheRecordedTraceMethod(t *testing.T) {
	for _, method := range []string{"debug_traceBlockByNumber", "trace_block"} {
		t.Run(method, func(t *testing.T) {
			fixture := newRPCSourceFixture(t)
			rpc := rawFixtureRPC(t, fixture)
			callTracer, parity, want := syntheticTraces(fixture)
			rpc.set(t, "debug_traceBlockByNumber 0x32", callTracer)
			rpc.set(t, "trace_block 0x32", parity)
			source := configuredSource(t, rpc, RPCSourceConfig{ChainID: fixture.chainID, TraceMethod: method})
			source.ProbeTraces(context.Background(), 50)
			envelope, err := source.Block(context.Background(), 50)
			if err != nil || !reflect.DeepEqual(envelope.Observations[0].InternalTransfers, want) ||
				envelope.Metadata[TraceMethodKey] != method {
				t.Fatalf("transfers %#v, metadata %v, err %v; want the block read with %s",
					envelope.Observations, envelope.Metadata, err, method)
			}
			other := "trace_block"
			if method == other {
				other = "debug_traceBlockByNumber"
			}
			if rpc.count(other) != 0 {
				t.Fatalf("calls = %v: a network read with %s was asked %s", rpc.calls, method, other)
			}
		})
	}
	// A later release's method, after a rollback: detected afresh, never a network left out.
	later := configuredSource(t, newRPCSourceFixture(t).rpc, RPCSourceConfig{ChainID: big.NewInt(1), TraceMethod: "trace_replayBlockTransactions"})
	if later.currentTraceMode() != traceModeUnknown {
		t.Fatalf("an unknown recorded method reads as mode %d, want it detected afresh", later.currentTraceMode())
	}
}

// Moves the node's head ("latest") or a tag ("-4" safe, "-3" finalized) to position.
func moveHead(rpc *rawFakeRPC, key string, position int64) {
	header := &types.Header{ParentHash: common.HexToHash("0x44"), Number: big.NewInt(position), GasLimit: 30_000_000, Time: 1_720_000_000}
	if key == "latest" {
		rpc.fakeRPC.blockNumber, key = uint64(position), header.Number.String()
	}
	rpc.fakeRPC.headers[key] = header
}

// The running process and a restart keep the method until the node confirms block 49, then both move.
func TestAPinnedTraceMethodThatStopsAnsweringSwitchesOnceTheNodeConfirmsTheLastBlockRead(t *testing.T) {
	policies := []struct {
		name      string
		config    RPCSourceConfig
		unconfirm func(*rawFakeRPC)
		confirm   func(*rawFakeRPC)
	}{
		{"three confirmations", RPCSourceConfig{Confirmations: fixedCount(3)},
			func(*rawFakeRPC) {}, // head 50: block 49 has two
			func(rpc *rawFakeRPC) { moveHead(rpc, "latest", 51) }},
		{"64 confirmations", RPCSourceConfig{Confirmations: fixedCount(64)},
			func(rpc *rawFakeRPC) { moveHead(rpc, "latest", 111) },
			func(rpc *rawFakeRPC) { moveHead(rpc, "latest", 112) }},
	}
	answers := map[string]error{
		"missing": methodMissing("debug_traceBlockByNumber"),
		"refused": refusalsThatNameNoMethod["HTTP 403 from a WAF"],
	}
	for _, policy := range policies {
		for answerName, answer := range answers {
			t.Run(policy.name+", "+answerName, func(t *testing.T) {
				fixture := newRPCSourceFixture(t)
				rpc := rawFixtureRPC(t, fixture)
				policy.unconfirm(rpc)
				callTracer, parity, want := syntheticTraces(fixture)
				rpc.set(t, "debug_traceBlockByNumber 0x32", callTracer)
				running := configuredSource(t, rpc, withChain(policy.config, fixture.chainID, ""))
				if got := traceMethodOf(t, running); got != "debug_traceBlockByNumber" {
					t.Fatalf("first read with %q", got)
				}

				rpc.errs["debug_traceBlockByNumber 0x32"] = answer
				rpc.set(t, "trace_block 0x32", parity)
				restarted := configuredSource(t, rpc, withChain(policy.config, fixture.chainID, "debug_traceBlockByNumber"))
				for name, source := range map[string]*RPCSource{"the running process": running, "a restart": restarted} {
					_, err := source.Block(context.Background(), 50)
					requireReadFailure(t, err, NodeTraceRefused)
					if !strings.Contains(err.Error(), "kept until the node confirms block 49") || source.currentTraceMode() != traceModeCallTracer {
						t.Fatalf("%s: %v, mode %d; want debug_traceBlockByNumber kept while block 49 is unconfirmed", name, err, source.currentTraceMode())
					}
				}
				if rpc.count("trace_block") != 0 {
					t.Fatalf("calls = %v: trace_block was asked while block 49 is unconfirmed", rpc.calls)
				}

				policy.confirm(rpc)
				for name, source := range map[string]*RPCSource{"the running process": running, "a restart": restarted} {
					envelope, err := source.Block(context.Background(), 50)
					if err != nil || !reflect.DeepEqual(envelope.Observations[0].InternalTransfers, want) ||
						envelope.Metadata[TraceMethodKey] != "trace_block" || source.currentTraceMode() != traceModeParity {
						t.Fatalf("%s once block 49 is confirmed: %#v, %v, %v; want the block read with trace_block",
							name, envelope.Observations, envelope.Metadata, err)
					}
				}
			})
		}
	}
}

// A count changed while the process runs decides the next switch: the source asks for it, never keeps it.
func TestATraceSwitchReadsTheNetworksCountAsItIsNow(t *testing.T) {
	fixture := newRPCSourceFixture(t)
	rpc := rawFixtureRPC(t, fixture)
	callTracer, parity, want := syntheticTraces(fixture)
	rpc.set(t, "debug_traceBlockByNumber 0x32", callTracer)
	var count atomic.Uint64
	count.Store(3)
	source := configuredSource(t, rpc, withChain(RPCSourceConfig{
		Confirmations: func(context.Context) (uint64, error) { return count.Load(), nil },
	}, fixture.chainID, ""))
	if got := traceMethodOf(t, source); got != "debug_traceBlockByNumber" {
		t.Fatalf("first read with %q", got)
	}
	rpc.errs["debug_traceBlockByNumber 0x32"] = methodMissing("debug_traceBlockByNumber")
	rpc.set(t, "trace_block 0x32", parity)
	if _, err := source.Block(context.Background(), 50); err == nil ||
		!strings.Contains(err.Error(), "kept until the node confirms block 49") {
		t.Fatalf("at 3 confirmations, block 49 two deep: %v, want the method kept", err)
	}
	// Head 50: block 49 has two, which the lowered count calls confirmed.
	count.Store(2)
	envelope, err := source.Block(context.Background(), 50)
	if err != nil || !reflect.DeepEqual(envelope.Observations[0].InternalTransfers, want) ||
		envelope.Metadata[TraceMethodKey] != "trace_block" {
		t.Fatalf("after the count fell to 2: %#v, %v, %v; want the block read with trace_block",
			envelope.Observations, envelope.Metadata, err)
	}
}

func withChain(config RPCSourceConfig, chainID *big.Int, method string) RPCSourceConfig {
	config.ChainID, config.TraceMethod = chainID, method
	return config
}

func fixedCount(count uint64) func(context.Context) (uint64, error) {
	return func(context.Context) (uint64, error) { return count, nil }
}

// A failing node (a timeout, pruned state) says nothing about the method, and a network with no policy never moves.
func TestAPinnedTraceMethodNeverMovesForAFailureOrWithoutAPolicy(t *testing.T) {
	cases := map[string]struct {
		config RPCSourceConfig
		err    error
		reason string
	}{
		"a timeout, confirmed":             {RPCSourceConfig{Confirmations: fixedCount(2)}, errors.New("execution timeout"), NodeTraceFailed},
		"pruned state, confirmed":          {RPCSourceConfig{Confirmations: fixedCount(2)}, prunedStateAnswers[0], NodeStateUnavailable},
		"missing, with no policy to count": {RPCSourceConfig{}, methodMissing("debug_traceBlockByNumber"), NodeTraceRefused},
	}
	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			fixture := newRPCSourceFixture(t)
			rpc := rawFixtureRPC(t, fixture)
			_, parity, _ := syntheticTraces(fixture)
			rpc.errs["debug_traceBlockByNumber 0x32"] = test.err
			rpc.set(t, "trace_block 0x32", parity)
			source := configuredSource(t, rpc, withChain(test.config, fixture.chainID, "debug_traceBlockByNumber"))
			_, err := source.Block(context.Background(), 50)
			var named *scan.ReadFailure
			if test.reason == "" && (err == nil || errors.As(err, &named)) {
				t.Fatalf("err %v: want the failing call itself", err)
			}
			if test.reason != "" {
				requireReadFailure(t, err, test.reason)
			}
			// Asked once: a failing node is not asked twice a block.
			if rpc.count("trace_block") != 0 || rpc.count("debug_traceBlockByNumber") != 1 || source.currentTraceMode() != traceModeCallTracer {
				t.Fatalf("calls %v, mode %d: want the block to wait on debug_traceBlockByNumber", rpc.calls, source.currentTraceMode())
			}
		})
	}
}

// Refuses a method's first call as a WAF would, then answers as the fake does.
type refusesOnce struct {
	*rawFakeRPC
	method  string
	refused bool
}

func (r *refusesOnce) CallContext(ctx context.Context, result any, method string, args ...any) error {
	if method == r.method && !r.refused {
		r.refused = true
		return refusalsThatNameNoMethod["HTTP 403 from a WAF"]
	}
	return r.rawFakeRPC.CallContext(ctx, result, method, args...)
}

// Once switching is allowed the recorded method is asked again first, so a passing refusal moves nothing.
func TestAPassingRefusalOfTheRecordedMethodKeepsIt(t *testing.T) {
	fixture := newRPCSourceFixture(t)
	rpc := rawFixtureRPC(t, fixture)
	callTracer, parity, want := syntheticTraces(fixture)
	rpc.set(t, "debug_traceBlockByNumber 0x32", callTracer)
	rpc.set(t, "trace_block 0x32", parity)
	source := configuredSource(t, &refusesOnce{rawFakeRPC: rpc, method: "trace_block"},
		RPCSourceConfig{ChainID: fixture.chainID, Confirmations: fixedCount(2), TraceMethod: "trace_block"})
	envelope, err := source.Block(context.Background(), 50)
	if err != nil || !reflect.DeepEqual(envelope.Observations[0].InternalTransfers, want) ||
		envelope.Metadata[TraceMethodKey] != "trace_block" || rpc.count("debug_traceBlockByNumber") != 0 {
		t.Fatalf("%#v, %v, %v, calls %v: want trace_block asked again and kept", envelope.Observations, envelope.Metadata, err, rpc.calls)
	}
}

// A detection that started before another read settled the method never overwrites it; a found one replaces none.
func TestAStaleDetectionNeverOverwritesTheSettledMethod(t *testing.T) {
	fixture := newRPCSourceFixture(t)
	source := configuredSource(t, rawFixtureRPC(t, fixture), RPCSourceConfig{ChainID: fixture.chainID, TraceMethod: "trace_block"})
	source.setTraceMode(traceModeUnknown, traceModeCallTracer)
	source.disableTraces(traceModeUnknown)
	if source.currentTraceMode() != traceModeParity {
		t.Fatalf("trace mode = %d, want trace_block kept", source.currentTraceMode())
	}
	none := configuredSource(t, rawFixtureRPC(t, fixture), RPCSourceConfig{ChainID: fixture.chainID})
	none.disableTraces(traceModeUnknown)
	none.setTraceMode(traceModeUnknown, traceModeCallTracer)
	if none.currentTraceMode() != traceModeCallTracer {
		t.Fatalf("trace mode = %d, want the method a read found to replace none", none.currentTraceMode())
	}
}
