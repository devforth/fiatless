package evm

import (
	"context"
	"log/slog"
	"strings"
	"testing"
)

// A node plan that lacks a method the scanner needs is named in one plain line: what is missing and what to pick,
// never the provider's own refusal.
func TestAPlanWithoutAMethodIsNamedInOnePlainLine(t *testing.T) {
	plans := map[string]map[string]error{
		"a node without the methods": {
			"debug_traceBlockByNumber": methodMissing("debug_traceBlockByNumber"),
			"trace_block":              methodMissing("trace_block"),
			"eth_getBlockReceipts":     methodMissing("eth_getBlockReceipts"),
		},
		"a provider's free plan": {
			"debug_traceBlockByNumber": &fakeRPCError{code: -32600,
				message: "debug_traceBlockByNumber is not available on the Free tier - upgrade to Growth for access"},
			"trace_block": &fakeRPCError{code: -32600,
				message: "trace_block is not available on the Free tier - upgrade to Growth for access"},
			"eth_getBlockReceipts": &fakeRPCError{code: -32600,
				message: "eth_getBlockReceipts is not available on the Free tier - upgrade to Growth for access"},
		},
	}
	for name, refusals := range plans {
		t.Run(name, func(t *testing.T) {
			fixture := newRPCSourceFixture(t)
			rpc := rawFixtureRPC(t, fixture)
			rpc.errs["debug_traceBlockByNumber 0x32"] = refusals["debug_traceBlockByNumber"]
			rpc.errs["trace_block 0x32"] = refusals["trace_block"]
			rpc.errs["eth_getBlockReceipts "+fixture.block.Hash().Hex()] = refusals["eth_getBlockReceipts"]
			logger, records := recordingLogger()
			source, err := NewRPCSource(rpc, RPCSourceConfig{ChainID: fixture.chainID, RequireTraces: true, Logger: logger})
			if err != nil {
				t.Fatal(err)
			}

			// Start: the trace probe on the head.
			source.ProbeTraces(context.Background(), 50)
			if !source.TracesUnavailable() {
				t.Fatal("both trace methods answered as missing, yet the probe kept them")
			}
			_, err = source.Block(context.Background(), 50)
			requireReadFailure(t, err, NodeNoTraceMethod)

			want := []string{
				"the node answers no trace call (debug_traceBlockByNumber with callTracer, or trace_block), so no block " +
					"with transactions is committed until it answers one: pick a node plan that has it or run your own node",
				"the node answers no eth_getBlockReceipts, so the scanner reads each transaction's receipt with a call of " +
					"its own and can fall behind a busy network: pick a node plan that has it or run your own node",
			}
			got := warnings(records)
			if len(got) != len(want) {
				t.Fatalf("warnings = %q, want %q", got, want)
			}
			for i := range want {
				if !strings.HasPrefix(got[i], want[i]) {
					t.Fatalf("warning %d = %q, want %q", i, got[i], want[i])
				}
			}
			for _, line := range append(got, err.Error()) {
				for _, raw := range []string{"does not exist", "Free tier", "-32601", "-32600"} {
					if strings.Contains(line, raw) {
						t.Fatalf("%q quotes the node's own refusal (%s)", line, raw)
					}
				}
			}
		})
	}
}

// Each warning with its attributes, so a raw answer carried in an attribute is seen too.
func warnings(records *recordingHandler) []string {
	records.mu.Lock()
	defer records.mu.Unlock()
	var lines []string
	for _, record := range records.records {
		if record.Level != slog.LevelWarn {
			continue
		}
		line := record.Message
		record.Attrs(func(attr slog.Attr) bool {
			line += " " + attr.Key + "=" + attr.Value.String()
			return true
		})
		lines = append(lines, line)
	}
	return lines
}
