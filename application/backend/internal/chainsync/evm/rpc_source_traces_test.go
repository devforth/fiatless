package evm

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math/big"
	"reflect"
	"strings"
	"testing"

	"fiatless/internal/chainsync/scan"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
)

// TestCallTracerAndParityTracesAgreeOnTheObservedBlock pins Ethereum block
// 25894910 (0x18b1ffe, 339 transactions), traced on 2026-09-03 through
// https://eth.drpc.org, which answers both debug_traceBlockByNumber
// {tracer: callTracer} (1,777,394 bytes) and trace_block (2,606,247 bytes,
// 2,962 traces); https://eth.merkle.io returned a byte-identical callTracer
// result. The fixtures keep, per frame, only the fields the parsers read
// (type, from, to, value, error, calls / action, traceAddress,
// transactionHash, transactionPosition), reduced with jq; nothing was altered
// or reordered. Both shapes yield the same 91 transfers: 95 value-bearing
// CALL frames that did not revert, minus four self-calls.
func TestCallTracerAndParityTracesAgreeOnTheObservedBlock(t *testing.T) {
	var entries []callTracerEntry
	if err := json.Unmarshal(fixtureJSON(t, "ethereum_25894910_calltracer.json.gz"), &entries); err != nil {
		t.Fatal(err)
	}
	var traces []parityTrace
	if err := json.Unmarshal(fixtureJSON(t, "ethereum_25894910_trace_block.json.gz"), &traces); err != nil {
		t.Fatal(err)
	}
	if len(entries) != 339 || len(traces) != 2962 {
		t.Fatalf("fixture sizes = %d entries, %d traces", len(entries), len(traces))
	}
	block := blockRead{transactions: make([]nodeTransaction, len(entries))}
	receipts := make([]*types.Receipt, len(entries))
	position := map[common.Hash]int{}
	for index, entry := range entries {
		block.transactions[index] = nodeTransaction{Hash: *entry.TxHash}
		receipts[index] = &types.Receipt{Status: types.ReceiptStatusSuccessful}
		position[*entry.TxHash] = index
	}

	fromCalls, err := callTracerTransfers(entries, block, receipts)
	if err != nil {
		t.Fatal(err)
	}
	fromParity, err := parityTransfers(traces, block, receipts)
	if err != nil {
		t.Fatal(err)
	}
	// The two tracers see the same transfers in the same order. Their paths
	// differ where a transaction called a precompile: geth's callTracer records
	// the STATICCALLs to ecrecover (0x01, 33 in this block) and identity (0x04,
	// 12) as frames, the Parity tracer omits precompile calls, so 10 of the 91
	// transfers sit at a lower index there. A key is therefore deterministic
	// per tracer family, and the source prefers callTracer wherever it exists.
	renumbered := 0
	for index := range fromCalls {
		if len(fromCalls[index]) != len(fromParity[index]) {
			t.Fatalf("transaction %d: callTracer %#v, trace_block %#v", index, fromCalls[index], fromParity[index])
		}
		for i := range fromCalls[index] {
			call, parity := fromCalls[index][i], fromParity[index][i]
			if call.From != parity.From || call.To != parity.To || call.ValueAtomic != parity.ValueAtomic {
				t.Fatalf("transaction %d transfer %d: callTracer %#v, trace_block %#v", index, i, call, parity)
			}
			if call.TracePath != parity.TracePath {
				renumbered++
			}
		}
	}
	if renumbered != 10 {
		t.Fatalf("paths renumbered between tracers = %d, want 10", renumbered)
	}
	total := 0
	for _, transfers := range fromCalls {
		total += len(transfers)
	}
	if total != 91 {
		t.Fatalf("internal transfers = %d, want 91", total)
	}

	// The first transfer of the block, ETH paid out by a contract at the end
	// of a swap: 0xa7e7429ce642 wei to 0x4838b106..., frame 3 of the root.
	first := fromCalls[position[common.HexToHash("0xaea8312ec8f970af5080278afba78a5cab49d7291f81d75b7345f1643d209d89")]]
	want := InternalTransfer{
		TracePath: "3", From: "0xd862cdcfeb856c32b3c4f7563f4811d8ddfd42e2",
		To: "0x4838b106fce9647bdf1e7877bf73ce8b0bad5f97", ValueAtomic: "184611696862786",
	}
	if len(first) != 1 || first[0] != want {
		t.Fatalf("first transfer = %#v, want %#v", first, want)
	}

	// Value moved under a reverted frame was undone and is not a transfer:
	// 0x41a7a0d0... reverted frame 0 (its children 0_0 and 0_2 carry value),
	// 0x122eb998... reverted at the root (0_1_0_0_1_0 and 0_1_0_0_2 carry value).
	for _, undone := range []struct {
		tx    string
		paths []string
	}{
		{"0x41a7a0d0e87d265cf99359a547c8b2137923b4e2539d6e82a503fcfaa4a1fdf0", []string{"0_0", "0_2"}},
		{"0x122eb9985840bc06083b2fa041b63939fd3698b1867e61472921be9f0675136d", []string{"0_1_0_0_1_0", "0_1_0_0_2"}},
	} {
		for _, transfer := range fromCalls[position[common.HexToHash(undone.tx)]] {
			for _, path := range undone.paths {
				if transfer.TracePath == path {
					t.Fatalf("transaction %s frame %s was credited although an ancestor reverted", undone.tx, path)
				}
			}
		}
	}
}

// TestBlockCreditsInternalTransfersTheDecoderKeysLikeHistory reads Polygon
// block 93117280 (polygonStateSyncRPC) with its callTracer result, traced on
// 2026-09-03 through https://polygon.drpc.org (1,329,674 bytes; tenderly and
// quiknode returned the same 55 entries), reduced to the fields the parser
// reads. Two transactions move MATIC below their root call, both paid by the
// ERC-4337 EntryPoint 0x00000000...da032 to a wallet; one transaction of the
// block reverted and contributes nothing. Each lands on the observation under
// the key the historical trace stream gives the same transfer.
func TestBlockCreditsInternalTransfersTheDecoderKeysLikeHistory(t *testing.T) {
	const entryPoint = "0x0000000071727de22e5e9d8baf0edac6f37da032"
	rpc := polygonStateSyncRPC(t)
	rpc.results["debug_traceBlockByNumber 0x58cdb60"] = fixtureJSON(t, "polygon_93117280_calltracer.json.gz")
	logger, records := recordingLogger()
	source := sourceWith(t, rpc, big.NewInt(137), logger)

	envelope, err := source.Block(context.Background(), polygonStateSyncBlock)
	if err != nil {
		t.Fatal(err)
	}
	got := map[int][]InternalTransfer{}
	for index, observation := range envelope.Observations {
		if observation.InternalTransfers != nil {
			got[index] = observation.InternalTransfers
		}
	}
	want := map[int][]InternalTransfer{
		16: {{TracePath: "3", From: entryPoint, To: "0xdb034a1485da0300175b07282f5a84af69c2493e", ValueAtomic: "75704889870929165"}},
		43: {{TracePath: "0_30", From: entryPoint, To: "0x47e7e6e606542937267382983e1452e78a148d4b", ValueAtomic: "814767663783826845"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("internal transfers = %#v, want %#v", got, want)
	}

	native := Asset{ChainAssetID: uuid.New(), Decimals: 18}
	decoded, err := mustDecoder(t, native, nil).Decode(envelope.Observations[16])
	if err != nil {
		t.Fatal(err)
	}
	const wantKey = "evm:0x8928f3a61779e8c2c4b0c97f5e65c1c097d9c7862becf6c32cbad16fa638481b:native:trace:3"
	var live *scan.Event
	for index := range decoded.Events {
		if decoded.Events[index].EventKey == wantKey {
			live = &decoded.Events[index]
		}
	}
	if live == nil || live.EventKind != EventKindNativeTransfer {
		t.Fatalf("events = %#v, want %s", decoded.Events, wantKey)
	}
	assertTransferEffects(t, live.Effects, native.ChainAssetID, entryPoint, "0xdb034a1485da0300175b07282f5a84af69c2493e",
		"-75704889870929165", "75704889870929165", "-0.075704889870929165", "0.075704889870929165")

	// History learns the hash from the indexer and the transfer from the same
	// node trace; it must name the event exactly as the live scanner did.

	// The method that answered is remembered; the other shape is never tried.
	if _, err := source.Block(context.Background(), polygonStateSyncBlock); err != nil {
		t.Fatal(err)
	}
	if rpc.count("debug_traceBlockByNumber") != 2 || rpc.count("trace_block") != 0 || records.count(slog.LevelWarn, "trace") != 0 {
		t.Fatalf("calls = %v, warnings = %d", rpc.calls, records.count(slog.LevelWarn, "trace"))
	}
}

// syntheticTraces builds both trace shapes for the typed fixture's one
// transaction, after the observed geth callTracer and erigon trace_block
// output: the contract 0x2000...02 pays 42 wei to the wallet 0x4000...04 in
// its first sub-call.
func syntheticTraces(f rpcSourceFixture) (callTracer []any, parity []any, want []InternalTransfer) {
	wallet := common.HexToAddress("0x4000000000000000000000000000000000000004")
	callTracer = []any{map[string]any{
		"txHash": f.tx.Hash(),
		"result": map[string]any{
			"type": "CALL", "from": f.from, "to": f.to, "value": "0x0",
			"calls": []any{map[string]any{"type": "CALL", "from": f.to, "to": wallet, "value": "0x2a"}},
		},
	}}
	parity = []any{
		map[string]any{
			"type": "call", "action": map[string]any{"callType": "call", "from": f.from, "to": f.to, "value": "0x0"},
			"traceAddress": []int{}, "transactionHash": f.tx.Hash(), "transactionPosition": 0, "subtraces": 1,
		},
		map[string]any{
			"type": "call", "action": map[string]any{"callType": "call", "from": f.to, "to": wallet, "value": "0x2a"},
			"traceAddress": []int{0}, "transactionHash": f.tx.Hash(), "transactionPosition": 0, "subtraces": 0,
		},
	}
	want = []InternalTransfer{{
		TracePath: "0", From: strings.ToLower(f.to.Hex()), To: strings.ToLower(wallet.Hex()), ValueAtomic: "42",
	}}
	return callTracer, parity, want
}

// TestTraceProbeFallsBackToParityThenSaysSoOnce pins the capability probe:
// debug_traceBlockByNumber first, trace_block when that is missing, neither
// is announced once and read without traces from then on; a failing trace is
// an error, and a method that answered may never disappear silently.
func TestTraceProbeFallsBackToParityThenSaysSoOnce(t *testing.T) {
	newSource := func(t *testing.T) (rpcSourceFixture, *rawFakeRPC, *RPCSource, *recordingHandler) {
		t.Helper()
		fixture := newRPCSourceFixture(t)
		rpc := rawFixtureRPC(t, fixture)
		logger, records := recordingLogger()
		return fixture, rpc, sourceWith(t, rpc, fixture.chainID, logger), records
	}
	read := func(t *testing.T, source *RPCSource) []InternalTransfer {
		t.Helper()
		envelope, err := source.Block(context.Background(), 50)
		if err != nil {
			t.Fatal(err)
		}
		return envelope.Observations[0].InternalTransfers
	}

	t.Run("trace_block serves a node without debug_traceBlockByNumber", func(t *testing.T) {
		fixture, rpc, source, records := newSource(t)
		_, parity, want := syntheticTraces(fixture)
		rpc.set(t, "trace_block 0x32", parity)
		for i := 0; i < 2; i++ {
			if got := read(t, source); !reflect.DeepEqual(got, want) {
				t.Fatalf("block %d transfers = %#v, want %#v", i, got, want)
			}
		}
		if rpc.count("debug_traceBlockByNumber") != 1 || rpc.count("trace_block") != 2 || records.count(slog.LevelWarn, "trace") != 0 {
			t.Fatalf("calls = %v, warnings = %d: debug_ probed once, trace_block used every block, nothing to warn", rpc.calls, records.count(slog.LevelWarn, "trace"))
		}
	})

	t.Run("a node with neither is read without traces and says so once", func(t *testing.T) {
		_, rpc, source, records := newSource(t)
		for i := 0; i < 2; i++ {
			if got := read(t, source); got != nil {
				t.Fatalf("block %d transfers = %#v, want none", i, got)
			}
		}
		if rpc.count("debug_traceBlockByNumber") != 1 || rpc.count("trace_block") != 1 {
			t.Fatalf("calls = %v: both methods probed once, never again", rpc.calls)
		}
		if records.count(slog.LevelWarn, "no trace method") != 1 {
			t.Fatalf("warnings = %d, want exactly one", records.count(slog.LevelWarn, "no trace method"))
		}
	})

	t.Run("a failing trace is an error and the probe is tried again", func(t *testing.T) {
		fixture, rpc, source, records := newSource(t)
		rpc.errs["debug_traceBlockByNumber 0x32"] = errors.New("execution timeout")
		_, err := source.Block(context.Background(), 50)
		if err == nil || !strings.Contains(err.Error(), "debug_traceBlockByNumber") || !strings.Contains(err.Error(), "execution timeout") {
			t.Fatalf("error = %v, want the failing trace call", err)
		}
		if rpc.count("trace_block") != 0 || records.count(slog.LevelWarn, "trace") != 0 {
			t.Fatalf("calls = %v, warnings = %d: a failure is not a missing method", rpc.calls, records.count(slog.LevelWarn, "trace"))
		}
		delete(rpc.errs, "debug_traceBlockByNumber 0x32")
		callTracer, _, want := syntheticTraces(fixture)
		rpc.set(t, "debug_traceBlockByNumber 0x32", callTracer)
		if got := read(t, source); !reflect.DeepEqual(got, want) {
			t.Fatalf("transfers = %#v, want %#v", got, want)
		}
	})

	t.Run("a method that answered may not disappear silently", func(t *testing.T) {
		fixture, rpc, source, records := newSource(t)
		callTracer, _, want := syntheticTraces(fixture)
		rpc.set(t, "debug_traceBlockByNumber 0x32", callTracer)
		if got := read(t, source); !reflect.DeepEqual(got, want) {
			t.Fatalf("transfers = %#v, want %#v", got, want)
		}
		rpc.errs["debug_traceBlockByNumber 0x32"] = methodMissing("debug_traceBlockByNumber")
		_, err := source.Block(context.Background(), 50)
		if err == nil || !strings.Contains(err.Error(), "does not exist") {
			t.Fatalf("error = %v, want the vanished method", err)
		}
		if rpc.count("trace_block") != 0 || records.count(slog.LevelWarn, "trace") != 0 {
			t.Fatalf("calls = %v, warnings = %d: no fallback and no warning after the probe", rpc.calls, records.count(slog.LevelWarn, "trace"))
		}
	})
}

// TestTraceParsersRefuseTracesThatDoNotMatchTheBlock covers the identity
// checks between a trace result and the block it claims to describe, and the
// receipt gate: a reverted transaction's frames are never transfers.
func TestTraceParsersRefuseTracesThatDoNotMatchTheBlock(t *testing.T) {
	fixture := newRPCSourceFixture(t)
	callTracer, parity, want := syntheticTraces(fixture)
	block := blockRead{transactions: []nodeTransaction{{Hash: fixture.tx.Hash()}}}
	succeeded := []*types.Receipt{{Status: types.ReceiptStatusSuccessful}}
	failed := []*types.Receipt{{Status: types.ReceiptStatusFailed}}
	decode := func(t *testing.T, value any, target any) {
		t.Helper()
		payload, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(payload, target); err != nil {
			t.Fatal(err)
		}
	}
	var entries []callTracerEntry
	decode(t, callTracer, &entries)
	var traces []parityTrace
	decode(t, parity, &traces)

	got, err := callTracerTransfers(entries, block, succeeded)
	if err != nil || !reflect.DeepEqual(got, [][]InternalTransfer{want}) {
		t.Fatalf("callTracer transfers = %#v, %v", got, err)
	}
	got, err = parityTransfers(traces, block, succeeded)
	if err != nil || !reflect.DeepEqual(got, [][]InternalTransfer{want}) {
		t.Fatalf("trace_block transfers = %#v, %v", got, err)
	}

	if got, err := callTracerTransfers(entries, block, failed); err != nil || got[0] != nil {
		t.Fatalf("callTracer transfers of a reverted transaction = %#v, %v", got, err)
	}
	if got, err := parityTransfers(traces, block, failed); err != nil || got[0] != nil {
		t.Fatalf("trace_block transfers of a reverted transaction = %#v, %v", got, err)
	}

	if _, err := callTracerTransfers(nil, block, succeeded); err == nil || !strings.Contains(err.Error(), "returned 0 traces for 1 transactions") {
		t.Fatalf("short callTracer result error = %v", err)
	}
	foreign := entries[0]
	other := common.HexToHash("0xbeef")
	foreign.TxHash = &other
	if _, err := callTracerTransfers([]callTracerEntry{foreign}, block, succeeded); err == nil || !strings.Contains(err.Error(), "trace 0 is for transaction") {
		t.Fatalf("foreign callTracer entry error = %v", err)
	}
	stranger := traces[1]
	stranger.TransactionHash = &other
	if _, err := parityTransfers([]parityTrace{stranger}, block, succeeded); err == nil || !strings.Contains(err.Error(), "not in the block") {
		t.Fatalf("stranger trace_block entry error = %v", err)
	}
	misplaced := traces[1]
	wrongPosition := uint64(7)
	misplaced.TransactionPosition = &wrongPosition
	if _, err := parityTransfers([]parityTrace{misplaced}, block, succeeded); err == nil || !strings.Contains(err.Error(), "block has it at 0") {
		t.Fatalf("misplaced trace_block entry error = %v", err)
	}
}
