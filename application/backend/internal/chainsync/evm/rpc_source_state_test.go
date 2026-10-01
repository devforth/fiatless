package evm

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"reflect"
	"testing"

	"fiatless/internal/chainsync/scan"
)

// How nodes answer a trace of state they pruned: collected 2026-09-30, plus geth's path scheme.
var prunedStateAnswers = []error{
	&fakeRPCError{code: -32000, message: "missing trie node"},
	&fakeRPCError{code: -32000, message: "historical state not available in path scheme yet"},
	&fakeRPCError{code: -32000, message: "state at block #46491457 is pruned"},
	&fakeRPCError{code: -32000, message: "Unknown state. First available state is 1"},
	&fakeRPCError{code: -32000, message: "Archive requests require a personal token. Get one at: https://www.allnodes.com/publicnode"},
}

func requireReadFailure(t *testing.T, err error, reason string) {
	t.Helper()
	var named *scan.ReadFailure
	if !errors.As(err, &named) || named.Reason != reason {
		t.Fatalf("error = %v, want the named reason %s", err, reason)
	}
}

func TestATraceOfPrunedStateIsNamedAndNeverTurnsTracesOff(t *testing.T) {
	for _, answer := range prunedStateAnswers {
		t.Run(answer.Error(), func(t *testing.T) {
			fixture := newRPCSourceFixture(t)
			rpc := rawFixtureRPC(t, fixture)
			source := sourceWith(t, rpc, fixture.chainID, nil)
			rpc.errs["debug_traceBlockByNumber 0x32"] = answer

			_, err := source.Block(context.Background(), 50)
			requireReadFailure(t, err, NodeStateUnavailable)
			if rpc.count("trace_block") != 0 || source.TracesUnavailable() {
				t.Fatalf("calls = %v: pruned state was read as a missing method", rpc.calls)
			}

			delete(rpc.errs, "debug_traceBlockByNumber 0x32")
			callTracer, _, want := syntheticTraces(fixture)
			rpc.set(t, "debug_traceBlockByNumber 0x32", callTracer)
			envelope, err := source.Block(context.Background(), 50)
			if err != nil || !reflect.DeepEqual(envelope.Observations[0].InternalTransfers, want) {
				t.Fatalf("once the node holds the state again: %#v, %v", envelope.Observations, err)
			}
		})
	}
}

func TestPrunedStateAfterTheMethodIsKnownIsNamedToo(t *testing.T) {
	fixture := newRPCSourceFixture(t)
	rpc := rawFixtureRPC(t, fixture)
	source := sourceWith(t, rpc, fixture.chainID, nil)
	callTracer, _, _ := syntheticTraces(fixture)
	rpc.set(t, "debug_traceBlockByNumber 0x32", callTracer)
	if _, err := source.Block(context.Background(), 50); err != nil {
		t.Fatal(err)
	}
	rpc.errs["debug_traceBlockByNumber 0x32"] = prunedStateAnswers[0]
	_, err := source.Block(context.Background(), 50)
	requireReadFailure(t, err, NodeStateUnavailable)
}

func TestANetworkThatRequiresTracesNeverReadsABlockWithoutThem(t *testing.T) {
	fixture := newRPCSourceFixture(t)
	rpc := rawFixtureRPC(t, fixture)
	source, err := NewRPCSource(rpc, RPCSourceConfig{
		ChainID: fixture.chainID, RequireTraces: true, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	for attempt := 0; attempt < 2; attempt++ {
		_, err := source.Block(context.Background(), 50)
		requireReadFailure(t, err, NodeNoTraceMethod)
	}
	if !source.TracesUnavailable() {
		t.Fatal("a node with neither trace method is not reported as such")
	}
}

func TestTheStartupProbeLearnsTheTraceMethodFromTheHead(t *testing.T) {
	probed := func(t *testing.T, prepare func(*rawFakeRPC)) (*RPCSource, *rawFakeRPC) {
		t.Helper()
		fixture := newRPCSourceFixture(t)
		rpc := rawFixtureRPC(t, fixture)
		prepare(rpc)
		source := sourceWith(t, rpc, fixture.chainID, nil)
		source.ProbeTraces(context.Background(), 50)
		return source, rpc
	}
	t.Run("callTracer", func(t *testing.T) {
		source, _ := probed(t, func(rpc *rawFakeRPC) { rpc.set(t, "debug_traceBlockByNumber 0x32", []any{}) })
		if source.currentTraceMode() != traceModeCallTracer {
			t.Fatalf("trace mode = %d, want callTracer", source.currentTraceMode())
		}
	})
	t.Run("trace_block", func(t *testing.T) {
		source, _ := probed(t, func(rpc *rawFakeRPC) { rpc.set(t, "trace_block 0x32", []any{}) })
		if source.currentTraceMode() != traceModeParity {
			t.Fatalf("trace mode = %d, want trace_block", source.currentTraceMode())
		}
	})
	t.Run("neither", func(t *testing.T) {
		source, _ := probed(t, func(*rawFakeRPC) {})
		if !source.TracesUnavailable() {
			t.Fatal("a node answering neither method is not reported")
		}
	})
	t.Run("a refusal written as a string result", func(t *testing.T) {
		source, _ := probed(t, func(rpc *rawFakeRPC) {
			rpc.set(t, "debug_traceBlockByNumber 0x32", "Method not supported")
			rpc.set(t, "trace_block 0x32", []any{})
		})
		if source.currentTraceMode() != traceModeParity {
			t.Fatalf("trace mode = %d, want trace_block after the string refusal", source.currentTraceMode())
		}
	})
	// Else a restart past the state window would leave a mainnet network out for good.
	t.Run("pruned state is not an answer", func(t *testing.T) {
		source, rpc := probed(t, func(rpc *rawFakeRPC) {
			rpc.errs["debug_traceBlockByNumber 0x32"] = prunedStateAnswers[1]
		})
		if source.currentTraceMode() != traceModeUnknown || rpc.count("trace_block") != 0 {
			t.Fatalf("trace mode = %d, calls = %v: pruned state decided the method", source.currentTraceMode(), rpc.calls)
		}
	})
	t.Run("a failure is not an answer", func(t *testing.T) {
		source, rpc := probed(t, func(rpc *rawFakeRPC) {
			rpc.errs["debug_traceBlockByNumber 0x32"] = errors.New("execution timeout")
		})
		if source.currentTraceMode() != traceModeUnknown || rpc.count("trace_block") != 0 {
			t.Fatalf("trace mode = %d, calls = %v: a timeout decided the method", source.currentTraceMode(), rpc.calls)
		}
	})
	t.Run("a node with no raw client", func(t *testing.T) {
		fixture := newRPCSourceFixture(t)
		source := sourceWith(t, fixture.rpc, fixture.chainID, nil)
		source.ProbeTraces(context.Background(), 50)
		if !source.TracesUnavailable() {
			t.Fatal("a typed-only node can trace nothing and is not reported")
		}
	})
}
