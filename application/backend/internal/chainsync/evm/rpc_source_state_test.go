package evm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"reflect"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"

	gethrpc "github.com/ethereum/go-ethereum/rpc"
)

// How nodes answer a trace of state they pruned: collected 2026-09-30, plus geth's path scheme.
var prunedStateAnswers = []error{
	&fakeRPCError{code: -32000, message: "missing trie node"},
	&fakeRPCError{code: -32000, message: "historical state not available in path scheme yet"},
	&fakeRPCError{code: -32000, message: "state at block #46491457 is pruned"},
	&fakeRPCError{code: -32000, message: "Unknown state. First available state is 1"},
	&fakeRPCError{code: -32000, message: "Archive requests require a personal token. Get one at: https://www.allnodes.com/publicnode"},
}

// None of these says the node lacks the method: a WAF, a gateway mid-deploy, an upstream outage.
var refusalsThatNameNoMethod = map[string]error{
	"HTTP 403 from a WAF": gethrpc.HTTPError{
		StatusCode: http.StatusForbidden, Status: "403 Forbidden", Body: []byte("<html>Access denied</html>"),
	},
	"HTTP 404 from a gateway mid-deploy": gethrpc.HTTPError{
		StatusCode: http.StatusNotFound, Status: "404 Not Found", Body: []byte("no route"),
	},
	"HTTP 405":                       gethrpc.HTTPError{StatusCode: http.StatusMethodNotAllowed},
	"HTTP 501":                       gethrpc.HTTPError{StatusCode: http.StatusNotImplemented},
	"restricted transport 403":       &restrictedStatus{code: http.StatusForbidden},
	"upstream service not available": &fakeRPCError{code: -32000, message: "upstream service not available, try again"},
}

func tracingSource(t *testing.T, rpc RPC, chainID *big.Int, requireTraces bool) *RPCSource {
	t.Helper()
	source, err := NewRPCSource(rpc, RPCSourceConfig{
		ChainID: chainID, RequireTraces: requireTraces, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	return source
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

// PublicNode: no debug_traceBlockByNumber, and trace_block past its window answers with pruned state.
func TestPrunedStateFromTraceBlockIsNamedAndNeverTurnsTracesOff(t *testing.T) {
	fixture := newRPCSourceFixture(t)
	rpc := rawFixtureRPC(t, fixture)
	source := sourceWith(t, rpc, fixture.chainID, nil)
	rpc.errs["trace_block 0x32"] = prunedStateAnswers[2]
	_, err := source.Block(context.Background(), 50)
	requireReadFailure(t, err, NodeStateUnavailable)
	if source.TracesUnavailable() {
		t.Fatal("pruned state from trace_block was read as a missing method")
	}

	delete(rpc.errs, "trace_block 0x32")
	_, parity, want := syntheticTraces(fixture)
	rpc.set(t, "trace_block 0x32", parity)
	envelope, err := source.Block(context.Background(), 50)
	if err != nil || !reflect.DeepEqual(envelope.Observations[0].InternalTransfers, want) {
		t.Fatalf("once the node holds the state again: %#v, %v", envelope.Observations, err)
	}
}

// A refused debug_traceBlockByNumber decides nothing about it, and a node that answers trace_block is read.
func TestARefusedCallTracerFallsThroughToTraceBlock(t *testing.T) {
	fixture := newRPCSourceFixture(t)
	rpc := rawFixtureRPC(t, fixture)
	source := tracingSource(t, rpc, fixture.chainID, true)
	rpc.errs["debug_traceBlockByNumber 0x32"] = refusalsThatNameNoMethod["HTTP 403 from a WAF"]
	_, parity, want := syntheticTraces(fixture)
	rpc.set(t, "trace_block 0x32", parity)
	envelope, err := source.Block(context.Background(), 50)
	if err != nil || !reflect.DeepEqual(envelope.Observations[0].InternalTransfers, want) ||
		source.currentTraceMode() != traceModeParity {
		t.Fatalf("transfers %#v, err %v, trace mode %d; want the block read through trace_block",
			envelope.Observations, err, source.currentTraceMode())
	}
}

// The block waits by name, never read without traces; the other method answers missing, as on geth or PublicNode.
func TestARefusalThatNamesNoMethodNeverTurnsTracesOff(t *testing.T) {
	for name, refusal := range refusalsThatNameNoMethod {
		for _, refused := range [][]string{{"debug_traceBlockByNumber"}, {"trace_block"}, {"debug_traceBlockByNumber", "trace_block"}} {
			for _, requireTraces := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s, %v refused, require traces %v", name, refused, requireTraces), func(t *testing.T) {
					fixture := newRPCSourceFixture(t)
					rpc := rawFixtureRPC(t, fixture)
					source := tracingSource(t, rpc, fixture.chainID, requireTraces)
					for _, method := range refused {
						rpc.errs[method+" 0x32"] = refusal
					}
					_, err := source.Block(context.Background(), 50)
					requireReadFailure(t, err, NodeTraceRefused)
					if source.TracesUnavailable() {
						t.Fatal("a refusal that names no method turned traces off")
					}

					for _, method := range refused {
						delete(rpc.errs, method+" 0x32")
					}
					callTracer, parity, want := syntheticTraces(fixture)
					if refused[0] == "trace_block" {
						rpc.set(t, "trace_block 0x32", parity)
					} else {
						rpc.set(t, "debug_traceBlockByNumber 0x32", callTracer)
					}
					envelope, err := source.Block(context.Background(), 50)
					if err != nil || !reflect.DeepEqual(envelope.Observations[0].InternalTransfers, want) {
						t.Fatalf("once the node traces again: %#v, %v", envelope.Observations, err)
					}
				})
			}
		}
	}
}

// R7: a restart during a refusal ends where the running process does, under the same name.
func TestTheRunningProcessAndARestartRideOutTheSameRefusal(t *testing.T) {
	fixture := newRPCSourceFixture(t)
	rpc := rawFixtureRPC(t, fixture)
	running := tracingSource(t, rpc, fixture.chainID, true)
	callTracer, _, want := syntheticTraces(fixture)
	rpc.set(t, "debug_traceBlockByNumber 0x32", callTracer)
	if _, err := running.Block(context.Background(), 50); err != nil {
		t.Fatal(err)
	}
	refusal := refusalsThatNameNoMethod["HTTP 403 from a WAF"]
	rpc.errs["debug_traceBlockByNumber 0x32"] = refusal
	_, err := running.Block(context.Background(), 50)
	requireReadFailure(t, err, NodeTraceRefused)
	if running.TracesUnavailable() {
		t.Fatal("the running process read the refusal as a node with no trace method")
	}

	restarted := tracingSource(t, rpc, fixture.chainID, true)
	restarted.ProbeTraces(context.Background(), 50)
	if restarted.TracesUnavailable() {
		t.Fatal("the restart read the refusal as a node with no trace method")
	}
	_, err = restarted.Block(context.Background(), 50)
	requireReadFailure(t, err, NodeTraceRefused)
	delete(rpc.errs, "debug_traceBlockByNumber 0x32")
	for _, source := range []*RPCSource{running, restarted} {
		envelope, err := source.Block(context.Background(), 50)
		if err != nil || !reflect.DeepEqual(envelope.Observations[0].InternalTransfers, want) {
			t.Fatalf("after the refusal: %#v, %v", envelope.Observations, err)
		}
	}
}

// Under RequireTraces the answer is never kept: a node that gains a method is read without a restart.
func TestANodeWithoutTraceMethodsIsAskedAgainEveryCycleWhereTracesAreRequired(t *testing.T) {
	fixture := newRPCSourceFixture(t)
	rpc := rawFixtureRPC(t, fixture)
	source := tracingSource(t, rpc, fixture.chainID, true)
	source.ProbeTraces(context.Background(), 50)
	if !source.TracesUnavailable() {
		t.Fatal("a node answering neither method is not reported")
	}
	for attempt := 0; attempt < 2; attempt++ {
		_, err := source.Block(context.Background(), 50)
		requireReadFailure(t, err, NodeNoTraceMethod)
	}
	if rpc.count("debug_traceBlockByNumber") != 3 || rpc.count("trace_block") != 3 {
		t.Fatalf("calls = %v: the probe and each cycle must ask both methods", rpc.calls)
	}

	callTracer, _, want := syntheticTraces(fixture)
	rpc.set(t, "debug_traceBlockByNumber 0x32", callTracer)
	for attempt := 0; attempt < 2; attempt++ {
		envelope, err := source.Block(context.Background(), 50)
		if err != nil || !reflect.DeepEqual(envelope.Observations[0].InternalTransfers, want) {
			t.Fatalf("once the node traces: %#v, %v", envelope.Observations, err)
		}
	}
	if source.TracesUnavailable() || rpc.count("trace_block") != 3 {
		t.Fatalf("traces unavailable = %v, calls = %v: the method found must be kept", source.TracesUnavailable(), rpc.calls)
	}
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
	// The other method answers missing, as on geth or PublicNode.
	t.Run("a refusal that names no method is not an answer", func(t *testing.T) {
		for name, refusal := range refusalsThatNameNoMethod {
			for _, method := range []string{"debug_traceBlockByNumber", "trace_block"} {
				source, _ := probed(t, func(rpc *rawFakeRPC) { rpc.errs[method+" 0x32"] = refusal })
				if source.currentTraceMode() != traceModeUnknown {
					t.Fatalf("%s from %s: trace mode = %d, want unknown", name, method, source.currentTraceMode())
				}
			}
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
