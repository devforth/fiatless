package evm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/httpclient"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
)

// Ethereum block 25894910 from both tracers; fixtures keep only the parsed fields, unaltered.
func TestCallTracerAndParityTracesAgreeOnTheObservedBlock(t *testing.T) {
	callTracer, parity := fixtureJSON(t, "ethereum_25894910_calltracer.json.gz"), fixtureJSON(t, "ethereum_25894910_trace_block.json.gz")
	var entries []callTracerEntry
	if err := json.Unmarshal(callTracer, &entries); err != nil {
		t.Fatal(err)
	}
	var traces []parityTrace
	if err := json.Unmarshal(parity, &traces); err != nil {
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
	reverted := 0
	for _, trace := range traces {
		if trace.TransactionHash != nil && len(trace.TraceAddress) == 0 && trace.Error != "" {
			receipts[position[*trace.TransactionHash]].Status = types.ReceiptStatusFailed
			reverted++
		}
	}
	if reverted == 0 {
		t.Fatal("no transaction of the block reverted")
	}

	fromCalls, err := callTracerTransfers(traceStream(t, callTracer), block, receipts)
	if err != nil {
		t.Fatal(err)
	}
	fromParity, err := parityTransfers(traceStream(t, parity), block, receipts)
	if err != nil {
		t.Fatal(err)
	}
	// Paths differ at precompile calls: callTracer records them as frames, Parity omits them,
	// so keys are deterministic only per tracer family; the source prefers callTracer.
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
	// Three of them a self-destruct's balance, which both tracers name alike.
	if total != 94 {
		t.Fatalf("internal transfers = %d, want 94", total)
	}

	first := fromCalls[position[common.HexToHash("0xaea8312ec8f970af5080278afba78a5cab49d7291f81d75b7345f1643d209d89")]]
	want := InternalTransfer{
		TracePath: "3", From: "0xd862cdcfeb856c32b3c4f7563f4811d8ddfd42e2",
		To: "0x4838b106fce9647bdf1e7877bf73ce8b0bad5f97", ValueAtomic: "184611696862786",
	}
	if len(first) != 1 || first[0] != want {
		t.Fatalf("first transfer = %#v, want %#v", first, want)
	}

	// Value moved under a reverted frame is undone and is not a transfer.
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

// Polygon block 93117280 via callTracer: two EntryPoint payouts below the root call, one revert.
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

	// The method that answered is remembered; the other shape is never tried.
	if _, err := source.Block(context.Background(), polygonStateSyncBlock); err != nil {
		t.Fatal(err)
	}
	if rpc.count("debug_traceBlockByNumber") != 2 || rpc.count("trace_block") != 0 || records.count(slog.LevelWarn, "trace") != 0 {
		t.Fatalf("calls = %v, warnings = %d", rpc.calls, records.count(slog.LevelWarn, "trace"))
	}
}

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
		for i := range 2 {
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
		for i := range 2 {
			if got := read(t, source); got != nil {
				t.Fatalf("block %d transfers = %#v, want none", i, got)
			}
		}
		if rpc.count("debug_traceBlockByNumber") != 1 || rpc.count("trace_block") != 1 {
			t.Fatalf("calls = %v: both methods probed once, never again", rpc.calls)
		}
		if records.count(slog.LevelWarn, "no trace call") != 1 {
			t.Fatalf("warnings = %d, want exactly one", records.count(slog.LevelWarn, "no trace call"))
		}
	})

	t.Run("a failing trace is an error and the probe is tried again", func(t *testing.T) {
		fixture, rpc, source, records := newSource(t)
		rpc.errs["debug_traceBlockByNumber 0x32"] = errors.New("execution timeout")
		_, err := source.Block(context.Background(), 50)
		requireReadFailure(t, err, NodeTraceFailed)
		if !strings.Contains(err.Error(), "debug_traceBlockByNumber") || !strings.Contains(err.Error(), "execution timeout") {
			t.Fatalf("error = %v, want the failing trace call named", err)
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
		requireReadFailure(t, err, NodeTraceRefused)
		if !strings.Contains(err.Error(), "does not exist") {
			t.Fatalf("error = %v, want the vanished method", err)
		}
		if rpc.count("trace_block") != 0 || records.count(slog.LevelWarn, "trace") != 0 {
			t.Fatalf("calls = %v, warnings = %d: no fallback and no warning after the probe", rpc.calls, records.count(slog.LevelWarn, "trace"))
		}
	})
}

// trace_block answers with a list and no count, so [] or a partial list must not read as "no internal transfers".
func TestAParityNodeThatDropsTracesIsAnError(t *testing.T) {
	t.Run("[] for a block with a transaction", func(t *testing.T) {
		fixture := newRPCSourceFixture(t)
		rpc := rawFixtureRPC(t, fixture)
		source := sourceWith(t, rpc, fixture.chainID, nil)
		_, parity, want := syntheticTraces(fixture)
		rpc.set(t, "trace_block 0x32", []any{})
		if _, err := source.Block(context.Background(), 50); err == nil || !strings.Contains(err.Error(), "0 root traces") {
			t.Fatalf("error = %v, want the empty trace list refused while probing", err)
		}
		rpc.set(t, "trace_block 0x32", parity)
		envelope, err := source.Block(context.Background(), 50)
		if err != nil || !reflect.DeepEqual(envelope.Observations[0].InternalTransfers, want) {
			t.Fatalf("transfers = %#v, %v, want %#v", envelope.Observations, err, want)
		}
		rpc.set(t, "trace_block 0x32", []any{})
		if _, err := source.Block(context.Background(), 50); err == nil || !strings.Contains(err.Error(), "0 root traces") {
			t.Fatalf("error = %v, want the empty trace list refused once trace_block is the method", err)
		}
	})

	t.Run("a partial list", func(t *testing.T) {
		rpc := polygonStateSyncRPC(t)
		var entries []callTracerEntry
		if err := json.Unmarshal(fixtureJSON(t, "polygon_93117280_calltracer.json.gz"), &entries); err != nil {
			t.Fatal(err)
		}
		// Every root but the last, the state-sync transaction.
		var traces []any
		for index, entry := range entries[:len(entries)-1] {
			traces = append(traces, map[string]any{
				"type": "call", "action": map[string]any{"callType": "call", "from": entry.Result.From, "to": entry.Result.To},
				"traceAddress": []int{}, "transactionHash": entry.TxHash, "transactionPosition": index,
			})
		}
		rpc.set(t, "trace_block 0x58cdb60", traces)
		_, err := sourceWith(t, rpc, big.NewInt(137), nil).Block(context.Background(), polygonStateSyncBlock)
		if err == nil || !strings.Contains(err.Error(), "0 root traces for transaction "+polygonStateSyncTx) {
			t.Fatalf("error = %v, want the state-sync transaction's missing root trace", err)
		}
	})
}

// Sepolia 11,761,117 is empty, and a public node timed out tracing it for 33 hours.
func TestAnEmptyBlockIsNeverTraced(t *testing.T) {
	fixture := newRPCSourceFixture(t)
	rpc := rawFixtureRPC(t, fixture)
	emptyBlock50(t, rpc, fixture)
	rpc.errs["debug_traceBlockByNumber 0x32"] = errors.New("execution timeout")
	rpc.errs["trace_block 0x32"] = errors.New("execution timeout")

	envelope, err := sourceWith(t, rpc, fixture.chainID, nil).Block(context.Background(), 50)
	if err != nil {
		t.Fatalf("empty block: %v", err)
	}
	if len(envelope.Observations) != 0 || envelope.Hash == "" {
		t.Fatalf("envelope = %#v, want the block with no observations", envelope)
	}
	if rpc.count("debug_traceBlockByNumber") != 0 || rpc.count("trace_block") != 0 {
		t.Fatalf("calls = %v: an empty block needs no trace", rpc.calls)
	}
}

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

	got, err := callTracerTransfers(traceStream(t, entries), block, succeeded)
	if err != nil || !reflect.DeepEqual(got, [][]InternalTransfer{want}) {
		t.Fatalf("callTracer transfers = %#v, %v", got, err)
	}
	got, err = parityTransfers(traceStream(t, traces), block, succeeded)
	if err != nil || !reflect.DeepEqual(got, [][]InternalTransfer{want}) {
		t.Fatalf("trace_block transfers = %#v, %v", got, err)
	}

	if got, err := callTracerTransfers(traceStream(t, entries), block, failed); err != nil || got[0] != nil {
		t.Fatalf("callTracer transfers of a reverted transaction = %#v, %v", got, err)
	}
	if got, err := parityTransfers(traceStream(t, traces), block, failed); err != nil || got[0] != nil {
		t.Fatalf("trace_block transfers of a reverted transaction = %#v, %v", got, err)
	}

	if _, err := callTracerTransfers(traceStream(t, nil), block, succeeded); err == nil || !strings.Contains(err.Error(), "returned 0 traces for 1 transactions") {
		t.Fatalf("short callTracer result error = %v", err)
	}
	if _, err := callTracerTransfers(traceStream(t, append(entries, entries[0])), block, succeeded); err == nil ||
		!strings.Contains(err.Error(), "more than 1 traces for 1 transactions") {
		t.Fatalf("long callTracer result error = %v", err)
	}
	foreign := entries[0]
	other := common.HexToHash("0xbeef")
	foreign.TxHash = &other
	if _, err := callTracerTransfers(traceStream(t, []callTracerEntry{foreign}), block, succeeded); err == nil || !strings.Contains(err.Error(), "trace 0 is for transaction") {
		t.Fatalf("foreign callTracer entry error = %v", err)
	}
	stranger := traces[1]
	stranger.TransactionHash = &other
	if _, err := parityTransfers(traceStream(t, []parityTrace{stranger}), block, succeeded); err == nil || !strings.Contains(err.Error(), "not in the block") {
		t.Fatalf("stranger trace_block entry error = %v", err)
	}
	misplaced := traces[1]
	wrongPosition := uint64(7)
	misplaced.TransactionPosition = &wrongPosition
	if _, err := parityTransfers(traceStream(t, []parityTrace{misplaced}), block, succeeded); err == nil || !strings.Contains(err.Error(), "block has it at 0") {
		t.Fatalf("misplaced trace_block entry error = %v", err)
	}
	// Exactly one root per transaction: a subtrace without its root, or a root twice, is refused.
	for name, list := range map[string][]parityTrace{
		"a subtrace without its root": traces[1:], "two roots": {traces[0], traces[0], traces[1]},
	} {
		if _, err := parityTransfers(traceStream(t, list), block, succeeded); err == nil || !strings.Contains(err.Error(), "root traces for transaction") {
			t.Fatalf("%s: trace_block error = %v", name, err)
		}
	}
}

// Only a call frame says that a transaction moved nothing: any other answer of a node or a proxy, and a root that failed
// where the receipt says it succeeded, is a failed trace.
func TestAnAnswerThatIsNoCallFrameIsAFailedTrace(t *testing.T) {
	fixture := newRPCSourceFixture(t)
	hash := fixture.tx.Hash().Hex()
	block := blockRead{hash: common.HexToHash("0xb1"), transactions: []nodeTransaction{{Hash: fixture.tx.Hash()}}}
	succeeded := []*types.Receipt{{Status: types.ReceiptStatusSuccessful}}
	reverted := []*types.Receipt{{Status: types.ReceiptStatusFailed}}
	entry := func(result string) string { return `[{"txHash":"` + hash + `","result":` + result + `}]` }
	root := func(action, more string) string {
		return `[{"type":"call","action":{` + action + `},"traceAddress":[],"transactionHash":"` + hash + `"` + more + `}]`
	}
	const sent = `"callType":"call","from":"0x01","to":"0x02","value":"0x0"`
	for name, scenario := range map[string]struct {
		answer string
		parse  func(*httpclient.JSONStream, blockRead, []*types.Receipt) ([][]InternalTransfer, error)
		// The same answer for a transaction that reverted moved nothing.
		revertedReads bool
	}{
		"a null entry":              {answer: `[null]`, parse: callTracerTransfers},
		"an entry with no result":   {answer: `[{"txHash":"` + hash + `"}]`, parse: callTracerTransfers},
		"null":                      {answer: entry(`null`), parse: callTracerTransfers},
		"an empty object":           {answer: entry(`{}`), parse: callTracerTransfers},
		"the struct logger's":       {answer: entry(`{"gas":21000,"failed":false,"returnValue":"","structLogs":[]}`), parse: callTracerTransfers},
		"an error in the result":    {answer: entry(`{"error":"execution timeout"}`), parse: callTracerTransfers},
		"a proxy's message":         {answer: entry(`{"message":"upgrade your plan"}`), parse: callTracerTransfers},
		"a frame with no sender":    {answer: entry(`{"type":"CALL","to":"0x02"}`), parse: callTracerTransfers},
		"a failed root":             {answer: entry(`{"type":"CALL","from":"0x01","error":"execution timeout"}`), parse: callTracerTransfers, revertedReads: true},
		"a parity root of no type":  {answer: strings.Replace(root(sent, ""), `"type":"call",`, "", 1), parse: parityTransfers},
		"a parity root of nobody":   {answer: root(`"callType":"call"`, ""), parse: parityTransfers},
		"a failed parity root":      {answer: root(sent, `,"error":"out of gas"`), parse: parityTransfers, revertedReads: true},
		"a parity answer of a fork": {answer: root(sent, `,"blockHash":"0x`+strings.Repeat("f0", 32)+`"`), parse: parityTransfers},
	} {
		if got, err := scenario.parse(traceStream(t, []byte(scenario.answer)), block, succeeded); err == nil {
			t.Errorf("%s reads as %#v", name, got)
		}
		if _, err := scenario.parse(traceStream(t, []byte(scenario.answer)), block, reverted); (err == nil) != scenario.revertedReads {
			t.Errorf("%s, of a reverted transaction: %v", name, err)
		}
	}
	// A frame below the root may be null, as a whole-answer decode read it, and the block's own hash is accepted.
	for name, read := range map[string]func() ([][]InternalTransfer, error){
		"a null call": func() ([][]InternalTransfer, error) {
			return callTracerTransfers(traceStream(t, []byte(entry(`{"type":"CALL","from":"0x01","calls":[null]}`))), block, succeeded)
		},
		"the block's own": func() ([][]InternalTransfer, error) {
			return parityTransfers(traceStream(t, []byte(root(sent, `,"blockHash":"`+block.hash.Hex()+`"`))), block, succeeded)
		},
	} {
		if got, err := read(); err != nil || len(got) != 1 || got[0] != nil {
			t.Errorf("%s = %#v, %v; want the transaction read with no transfers", name, got, err)
		}
	}
	// Alone, by its hash, a transaction's traces must name the block: a pool's backend on a fork has it too.
	for more, reads := range map[string]bool{"": false, `,"blockHash":"` + block.hash.Hex() + `"`: true} {
		if _, err := parityTraces(traceStream(t, []byte(root(sent, more))), block, succeeded, 0); (err == nil) != reads {
			t.Errorf("a transaction's own traces with %q: %v", more, err)
		}
	}
}

// A contract that self-destructs to a deposit address moves its balance there, which its history proof then reads
// on the node, so both tracers credit it; under a reverted ancestor it moved nothing.
func TestASelfDestructsBalanceIsCreditedToItsBeneficiary(t *testing.T) {
	hash := common.HexToHash("0x" + strings.Repeat("5d", 32))
	block := blockRead{transactions: []nodeTransaction{{Hash: hash}}}
	succeeded := []*types.Receipt{{Status: types.ReceiptStatusSuccessful}}
	const caller, contract, wallet = "0x1111111111111111111111111111111111111111",
		"0x2222222222222222222222222222222222222222", "0x3333333333333333333333333333333333333333"
	want := []InternalTransfer{{TracePath: "0_0", From: contract, To: wallet, ValueAtomic: "42"}}
	for name, reverted := range map[string]bool{"a self-destruct": false, "under a reverted frame": true} {
		failure := ""
		if reverted {
			failure = `,"error":"execution reverted"`
		}
		callTracer := `[{"txHash":"` + hash.Hex() + `","result":{"type":"CALL","from":"` + caller + `","to":"` +
			contract + `","value":"0x0","calls":[{"type":"CALL","from":"` + contract + `","to":"` + contract +
			`","value":"0x0","calls":[{"type":"SELFDESTRUCT","from":"` + contract + `","to":"` + wallet +
			`","value":"0x2a"}]` + failure + `}]}}]`
		call := func(address, failure string) string {
			return `{"type":"call","action":{"callType":"call","from":"` + caller + `","to":"` + contract +
				`","value":"0x0"},"traceAddress":` + address + `,"transactionHash":"` + hash.Hex() + `"` + failure + `}`
		}
		parity := `[` + call(`[]`, "") + `,` + call(`[0]`, failure) + `,{"type":"suicide","action":{"address":"` +
			contract + `","refundAddress":"` + wallet + `","balance":"0x2a"},"traceAddress":[0,0],"transactionHash":"` +
			hash.Hex() + `","transactionPosition":0}]`
		fromCalls, err := callTracerTransfers(traceStream(t, []byte(callTracer)), block, succeeded)
		if err != nil {
			t.Fatal(err)
		}
		fromParity, err := parityTransfers(traceStream(t, []byte(parity)), block, succeeded)
		if err != nil {
			t.Fatal(err)
		}
		expected := want
		if reverted {
			expected = nil
		}
		if !reflect.DeepEqual(fromCalls[0], expected) || !reflect.DeepEqual(fromParity[0], expected) {
			t.Fatalf("%s: callTracer %#v, trace_block %#v, want %#v", name, fromCalls[0], fromParity[0], expected)
		}
	}
}

// A node client that streams answers it serves; its CallContext still records any whole-answer read.
type streamingFakeRPC struct {
	*rawFakeRPC
	streamed []string
}

func (r *streamingFakeRPC) StreamCall(
	_ context.Context, method string, args []any, read func(*httpclient.JSONStream) error,
) error {
	key := method + " " + fmt.Sprint(args[0])
	r.mu.Lock()
	r.streamed = append(r.streamed, key)
	payload := r.results[key]
	r.mu.Unlock()
	if payload == nil {
		return methodMissing(method)
	}
	return read(httpclient.NewJSONStream(bytes.NewReader(payload), traceValueBytes))
}

// A trace answer has no gas-bounded size, so a node client that can stream it is read that way, never whole.
func TestTracesAreStreamedWhenTheNodeClientCan(t *testing.T) {
	fixture := newRPCSourceFixture(t)
	rpc := &streamingFakeRPC{rawFakeRPC: rawFixtureRPC(t, fixture)}
	callTracer, _, want := syntheticTraces(fixture)
	rpc.set(t, "debug_traceBlockByNumber 0x32", callTracer)

	envelope, err := sourceWith(t, rpc, fixture.chainID, nil).Block(context.Background(), 50)
	if err != nil || !reflect.DeepEqual(envelope.Observations[0].InternalTransfers, want) {
		t.Fatalf("transfers = %#v, %v; want %#v", envelope.Observations, err, want)
	}
	if rpc.count("debug_traceBlockByNumber") != 0 || !slices.Contains(rpc.streamed, "debug_traceBlockByNumber 0x32") {
		t.Fatalf("whole-answer calls %v, streamed %v; want the trace streamed only", rpc.calls, rpc.streamed)
	}
}

// The callTracer entry as a node answers it, for building answers in tests.
type callTracerEntry struct {
	TxHash *common.Hash `json:"txHash"`
	Result struct {
		From string `json:"from"`
		To   string `json:"to"`
	} `json:"-"`
	Frame json.RawMessage `json:"result"`
	Error string          `json:"error,omitempty"`
}

func (e *callTracerEntry) UnmarshalJSON(data []byte) error {
	type plain callTracerEntry
	if err := json.Unmarshal(data, (*plain)(e)); err != nil {
		return err
	}
	if len(e.Frame) == 0 {
		return nil
	}
	return json.Unmarshal(e.Frame, &e.Result)
}

// A trace answer as the parsers read it: JSON (bytes as they are, anything else encoded), a value at a time.
func traceStream(t *testing.T, answer any) *httpclient.JSONStream {
	t.Helper()
	encoded, ok := answer.([]byte)
	if !ok {
		var err error
		if encoded, err = json.Marshal(answer); err != nil {
			t.Fatal(err)
		}
	}
	return httpclient.NewJSONStream(bytes.NewReader(encoded), traceValueBytes)
}
