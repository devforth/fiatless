package evm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/httpclient"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
)

type InternalTransfer struct {
	TracePath   string
	From        string
	To          string
	ValueAtomic string
}

type traceMode uint8

const (
	traceModeUnknown    traceMode = iota
	traceModeCallTracer           // debug_traceBlockByNumber {tracer: callTracer}: geth, bor, erigon, reth, nethermind
	traceModeParity               // trace_block: erigon and the OpenEthereum lineage
	traceModeNone                 // both reported missing: asked again each block under RequireTraces, kept without it
)

// Names a block's trace method in its metadata; trace_block omits precompile calls, so paths differ.
const TraceMethodKey = "trace_method"

func (m traceMode) method() string {
	switch m {
	case traceModeCallTracer:
		return "debug_traceBlockByNumber"
	case traceModeParity:
		return "trace_block"
	}
	return ""
}

// A method this release does not know (a later one's, after a rollback) is detected afresh.
func traceModeOf(method string) traceMode {
	for _, mode := range []traceMode{traceModeCallTracer, traceModeParity} {
		if mode.method() == method {
			return mode
		}
	}
	return traceModeUnknown
}

func (m traceMode) metadata() map[string]any {
	if method := m.method(); method != "" {
		return map[string]any{TraceMethodKey: method}
	}
	return nil
}

// For answers read a value at a time. Only a call marked Unbudgeted, the traces, skips the client's ceiling: a trace
// frame's input repeats its caller's memory, which costs no gas, so a block's traces can run to gigabytes.
type StreamRPC interface {
	StreamCall(ctx context.Context, method string, args []any, read func(*httpclient.JSONStream) error) error
}

// The most one value of a trace answer may span, a frame's input: at most its caller's memory, some MBs.
const traceValueBytes = 64 << 20

// A call frame costs at least some 100 gas: no block allows this many, so past it the node is broken.
const maximumTraceFrames = 4_000_000

// The EVM's call depth limit, plus the transaction's own frame.
const maximumCallDepth = 1025

type parityTrace struct {
	Type   string `json:"type"`
	Action struct {
		CallType string       `json:"callType"`
		From     string       `json:"from"`
		To       string       `json:"to"`
		Value    *hexutil.Big `json:"value"`
		// A suicide's: the contract, its beneficiary and the balance it moved.
		Address       string       `json:"address"`
		RefundAddress string       `json:"refundAddress"`
		Balance       *hexutil.Big `json:"balance"`
	} `json:"action"`
	Error               string       `json:"error"`
	TraceAddress        []uint64     `json:"traceAddress"`
	BlockHash           common.Hash  `json:"blockHash"`
	TransactionHash     *common.Hash `json:"transactionHash"`
	TransactionPosition *uint64      `json:"transactionPosition"`
}

// Scanner failure reasons for a node that cannot trace a block; each retries the block, never skips it.
const (
	// Past a full node's state window (~128 blocks) every trace fails until the node keeps more state.
	NodeStateUnavailable = "evm_node_state_unavailable"
	// Where RPCSourceConfig.RequireTraces holds, as every composed network does; without it such a node credits
	// without traces.
	NodeNoTraceMethod = "evm_node_no_trace_method"
	// A trace refused without the method named as missing (a bare HTTP 403, a gateway's 404); decides nothing.
	NodeTraceRefused = "evm_node_trace_refused"
	// Past the node's receipt retention: no receipts for a block with transactions, or geth's pruned history.
	NodeHistoryUnavailable = "evm_node_history_unavailable"
	// Block and receipts read, the trace failed: a tracer timeout, a dropped connection, a run cut while it answered.
	NodeTraceFailed = "evm_node_trace_failed"
)

// The live scanner's run ended before its first block did; the runtime names it, and a committed step clears it.
const NodeSlowerThanRun = "evm_node_slower_than_run"

// What to pick when a node's plan lacks a method the scanner needs; the provider's own words never reach the operator.
const PlanAdvice = "pick a node plan that has it or run your own node"

// The capability a node without a trace method lacks, in the words every operator-facing line uses.
const NoTraceCall = "the node answers no trace call (debug_traceBlockByNumber with callTracer, or trace_block)"

var ErrNoTraceMethod = errors.New(NoTraceCall + ": " + PlanAdvice)

// Collected from real nodes on 2026-09-30 and 2026-12-26 and from the clients' sources; some say "not available", as
// for a missing method.
var missingStatePhrases = []string{
	"missing trie node",          // geth hash scheme, bsc
	"historical state",           // geth: "historical state not available in path scheme yet", "required historical state unavailable"
	"state not available",        // geth from 1.17: "state not available: 0x..."
	"is pruned",                  // reth: "state at block #N is pruned"
	"pruned history unavailable", // reth, erigon, code 4444: "pruned history unavailable: requested N, earliest available M"
	"due to pruning",             // erigon: "old data not available due to pruning"
	"no state available",         // nethermind: "No state available for block N"
	"world state unavailable",    // besu
	"unknown state",              // drpc: "Unknown state. First available state is 1"
	"archive requests require",   // publicnode: "Archive requests require a personal token"
}

func missingState(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	for _, phrase := range missingStatePhrases {
		if strings.Contains(message, phrase) {
			return true
		}
	}
	return false
}

func namedTraceError(err error) error {
	if err == nil {
		return nil
	}
	if missingState(err) {
		return &scan.ReadFailure{Reason: NodeStateUnavailable, Err: err}
	}
	// A known method now answering missing or refused waits under the name a restart gives it; "" matches any method.
	if answerOf(err, "") != answerFailed {
		return &scan.ReadFailure{Reason: NodeTraceRefused, Err: err}
	}
	return &scan.ReadFailure{Reason: NodeTraceFailed, Err: err}
}

// Once a trace method answered, its later failures are errors, or crediting depends on latency.
// Also returns the mode the block was read with.
func (s *RPCSource) blockInternalTransfers(
	ctx context.Context, position uint64, block blockRead, receipts []*types.Receipt,
) (_ [][]InternalTransfer, _ traceMode, err error) {
	mode := s.currentTraceMode()
	background := httpclient.IsBackground(ctx)
	var alone *aloneRead
	if !background {
		alone = s.aloneFor(ctx, position, block, receipts)
	}
	// No transactions, no internal transfers; some nodes hang tracing such a block.
	if len(block.transactions) == 0 {
		return nil, mode, nil
	}
	if held := s.traceBackoff.heldFor(block.hash, s.clock()); held != nil {
		return nil, mode, held
	}
	// A prefetch's outcome is read again by the step, which alone decides what the block waits on.
	if !background {
		defer func() { s.traceBackoff.note(block.hash, err, alone != nil) }()
	} else if s.traceBackoff.unsettled() {
		return nil, mode, errTraceLeftToTheStep
	}
	raw, ok := s.rpc.(RawRPC)
	if !ok {
		return nil, traceModeNone, s.withoutTraces()
	}
	// Between two rounds the block is asked whole: one good answer, of a pool's or of a node slow for a while, keeps all.
	if alone != nil && s.clock().Before(alone.until) {
		mode := alone.mode
		transfers, err := s.traceBlock(ctx, raw, mode, position, block, receipts)
		if err != nil {
			return nil, mode, namedTraceError(alone.goesOn("asked again from " + alone.until.UTC().Format(time.RFC3339)))
		}
		return transfers, mode, nil
	}
	if alone != nil {
		if err := s.traceAlone(ctx, raw, alone, position, block, receipts); err == nil {
			transfers, err := s.readAlone(ctx, alone, position, block)
			return transfers, alone.mode, err
		} else if answerOf(err, "") == answerFailed {
			return nil, mode, namedTraceError(err)
		}
		// The node traces no transaction this way: the block is asked whole again, in its other way if it has one.
	}
	switch mode {
	case traceModeCallTracer, traceModeParity:
		transfers, err := s.traceBlock(ctx, raw, mode, position, block, receipts)
		if err == nil || answerOf(err, "") == answerFailed {
			return transfers, mode, namedTraceError(err)
		}
		// A switch renames stored transfers, so only once the node confirms the block before this one.
		if !s.confirmedOnNode(ctx, position, math.MaxInt64) {
			return nil, mode, namedTraceError(fmt.Errorf("%w; kept until the node confirms block %d", err, position-1))
		}
	case traceModeNone:
		// RequireTraces never stops asking: a node that gains a method is read from the next cycle.
		if !s.requireTraces {
			return nil, mode, nil
		}
	}
	return s.detectTraces(ctx, raw, mode, position, block, receipts)
}

// The current method is asked first, so a passing refusal does not move a network to the other one.
func (s *RPCSource) detectTraces(
	ctx context.Context, raw RawRPC, from traceMode, position uint64, block blockRead, receipts []*types.Receipt,
) ([][]InternalTransfer, traceMode, error) {
	order := []traceMode{traceModeCallTracer, traceModeParity}
	if from == traceModeParity {
		order = []traceMode{traceModeParity, traceModeCallTracer}
	}
	errs := make(map[traceMode]error, len(order))
	for _, mode := range order {
		transfers, err := s.traceBlock(ctx, raw, mode, position, block, receipts)
		if err == nil {
			s.setTraceMode(from, mode)
			return transfers, mode, nil
		}
		if answerOf(err, mode.method()) == answerFailed {
			// The node has this method and not the first: the block may hold what no node traces, and is read by this one.
			if answerOf(errs[order[0]], order[0].method()) == answerMissing {
				s.setTraceMode(from, mode)
			}
			return nil, from, namedTraceError(err)
		}
		errs[mode] = err
	}
	callTracerErr, parityErr := errs[traceModeCallTracer], errs[traceModeParity]
	if !lacksBothTraceMethods(callTracerErr, parityErr) {
		return nil, from, &scan.ReadFailure{Reason: NodeTraceRefused, Err: fmt.Errorf("%w; %w", callTracerErr, parityErr)}
	}
	s.disableTraces(from)
	return nil, traceModeNone, s.withoutTraces()
}

// Whether the node counts the block before position as confirmed under the network's policy, or has enough blocks above
// it, whichever comes first.
func (s *RPCSource) confirmedOnNode(ctx context.Context, position, enough uint64) bool {
	if position == 0 || s.confirmations == nil {
		return false
	}
	confirmations, err := s.confirmations(ctx)
	if err != nil || confirmations == 0 {
		return false
	}
	heads, err := s.Heads(ctx)
	if err != nil {
		return false
	}
	parent := position - 1
	return heads.Observed.Position >= parent+min(confirmations-1, enough)
}

// A refusal that names no method decides nothing: the block is retried, never read without traces.
func lacksBothTraceMethods(callTracerErr, parityErr error) bool {
	return answerOf(callTracerErr, "debug_traceBlockByNumber") == answerMissing &&
		answerOf(parityErr, "trace_block") == answerMissing
}

func (s *RPCSource) withoutTraces() error {
	if s.requireTraces {
		return &scan.ReadFailure{Reason: NodeNoTraceMethod, Err: ErrNoTraceMethod}
	}
	return nil
}

// On a block the node surely holds state for; an answer other than "missing" leaves the
// question to the first block with transactions.
func (s *RPCSource) ProbeTraces(ctx context.Context, position uint64) {
	raw, ok := s.rpc.(RawRPC)
	if !ok {
		s.disableTraces(traceModeUnknown)
		return
	}
	if s.currentTraceMode() != traceModeUnknown {
		return
	}
	probe := func(method string, args ...any) error {
		return s.traceCall(ctx, raw, method, args, func(stream *httpclient.JSONStream) error {
			return readTraceList(stream, stream.Skip)
		})
	}
	block := hexutil.EncodeUint64(position)
	callTracerErr := probe("debug_traceBlockByNumber", block, map[string]any{"tracer": "callTracer"})
	if callTracerErr == nil {
		s.setTraceMode(traceModeUnknown, traceModeCallTracer)
		return
	}
	if answerOf(callTracerErr, "debug_traceBlockByNumber") == answerFailed {
		return
	}
	parityErr := probe("trace_block", block)
	if parityErr == nil {
		s.setTraceMode(traceModeUnknown, traceModeParity)
		return
	}
	if lacksBothTraceMethods(callTracerErr, parityErr) {
		s.disableTraces(traceModeUnknown)
	}
}

// A node that answers no trace method: native value sent from contracts is not credited.
func (s *RPCSource) TracesUnavailable() bool {
	return s.currentTraceMode() == traceModeNone
}

func (s *RPCSource) currentTraceMode() traceMode {
	s.capabilityMu.Lock()
	defer s.capabilityMu.Unlock()
	return s.traceMode
}

// From the mode the caller saw, or none: a method another read settled is never overwritten.
func (s *RPCSource) setTraceMode(from, to traceMode) {
	s.capabilityMu.Lock()
	defer s.capabilityMu.Unlock()
	if s.traceMode == from || s.traceMode == traceModeNone {
		s.traceMode = to
	}
}

// Both methods answered as missing, so the line says what the plan lacks and never quotes the node.
func (s *RPCSource) disableTraces(from traceMode) {
	s.capabilityMu.Lock()
	defer s.capabilityMu.Unlock()
	if s.traceMode != from || from == traceModeNone {
		return
	}
	s.traceMode = traceModeNone
	consequence := "native value sent to deposit wallets from contracts will not be credited on this chain"
	if s.requireTraces {
		consequence = "no block with transactions is committed until it answers one"
	}
	s.logger.Warn(NoTraceCall+", so "+consequence+": "+PlanAdvice, "chain_id", s.chainID.String())
}

func (s *RPCSource) traceBlock(
	ctx context.Context, raw RawRPC, mode traceMode, position uint64, block blockRead, receipts []*types.Receipt,
) ([][]InternalTransfer, error) {
	parse := callTracerTransfers
	args := []any{hexutil.EncodeUint64(position), map[string]any{"tracer": "callTracer"}}
	switch mode {
	case traceModeCallTracer:
	case traceModeParity:
		parse, args = parityTransfers, []any{hexutil.EncodeUint64(position)}
	default:
		return nil, fmt.Errorf("unknown trace mode %d", mode)
	}
	var transfers [][]InternalTransfer
	err := s.traceCall(ctx, raw, mode.method(), args, func(stream *httpclient.JSONStream) (err error) {
		transfers, err = parse(stream, block, receipts)
		return err
	})
	return transfers, err
}

// Traces have no size a budget could hold them to.
func (s *RPCSource) traceCall(
	ctx context.Context, raw RawRPC, method string, args []any, read func(*httpclient.JSONStream) error,
) error {
	return s.streamCall(httpclient.Unbudgeted(ctx), raw, method, args, read)
}

// Streamed where the node client can; otherwise the whole answer, read through the same parser.
func (s *RPCSource) streamCall(
	ctx context.Context, raw RawRPC, method string, args []any, read func(*httpclient.JSONStream) error,
) error {
	if streaming, ok := s.rpc.(StreamRPC); ok {
		if err := streaming.StreamCall(ctx, method, args, read); err != nil {
			return fmt.Errorf("%s: %w", method, err)
		}
		return nil
	}
	var payload json.RawMessage
	if err := raw.CallContext(ctx, &payload, method, args...); err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	if len(bytes.TrimSpace(payload)) == 0 {
		payload = json.RawMessage("null")
	}
	if err := read(httpclient.NewJSONStream(bytes.NewReader(payload), traceValueBytes)); err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	return nil
}

// A string result is a hosted provider's word for an unsupported method; null lists none.
func readTraceList(stream *httpclient.JSONStream, element func() error) error {
	token, err := stream.Token()
	if err != nil {
		return err
	}
	switch token := token.(type) {
	case nil:
		return nil
	case string:
		return &resultMessageError{message: token}
	case json.Delim:
		if token == '[' {
			return stream.Elements(element)
		}
	}
	return fmt.Errorf("want a list, got %v", token)
}

// Counts every frame or trace read: past maximumTraceFrames the node is broken, not the block large.
type traceCounter int

func (c *traceCounter) next() error {
	if *c++; *c > maximumTraceFrames {
		return fmt.Errorf("%w: more than %d call frames", httpclient.ErrTooManyRows, maximumTraceFrames)
	}
	return nil
}

func callTracerTransfers(stream *httpclient.JSONStream, block blockRead, receipts []*types.Receipt) ([][]InternalTransfer, error) {
	transfers := make([][]InternalTransfer, len(block.transactions))
	var frames traceCounter
	index := 0
	err := readTraceList(stream, func() error {
		if index == len(block.transactions) {
			if _, err := stream.Token(); err != nil {
				return err
			}
			return fmt.Errorf("node returned more than %d traces for %d transactions", index, len(block.transactions))
		}
		var txHash *common.Hash
		var failure string
		var root callFrame
		if err := traceObject(stream, func(key string) (err error) {
			switch key {
			case "txHash":
				return stream.Decode(&txHash)
			case "error":
				return stream.Decode(&failure)
			case "result":
				root, err = readCallFrame(stream, &frames, nil)
				return err
			}
			return stream.Skip()
		}); err != nil {
			return fmt.Errorf("trace %d: %w", index, err)
		}
		if failure != "" {
			return fmt.Errorf("trace %d: %s", index, failure)
		}
		if txHash != nil && *txHash != block.transactions[index].Hash {
			return fmt.Errorf("trace %d is for transaction %s, block has %s", index, txHash.Hex(), block.transactions[index].Hash.Hex())
		}
		moved, err := root.moved(receipts[index])
		if err != nil {
			return fmt.Errorf("trace %d: %w", index, err)
		}
		transfers[index] = moved
		index++
		return nil
	})
	if err != nil {
		return nil, err
	}
	if index != len(block.transactions) {
		return nil, fmt.Errorf("node returned %d traces for %d transactions", index, len(block.transactions))
	}
	return transfers, nil
}

// Reads an object's fields; null is an object with none, as a whole-answer decode reads it.
func traceObject(stream *httpclient.JSONStream, field func(key string) error) error {
	token, err := stream.Token()
	if err != nil || token == nil {
		return err
	}
	if message, ok := token.(string); ok {
		return &resultMessageError{message: message}
	}
	if token != json.Delim('{') {
		return fmt.Errorf("want an object, got %v", token)
	}
	return stream.Fields(field)
}

type callFrame struct {
	kind, from, failure string
	// What it and its subtree moved, in call order; nothing when it errored, which undoes the whole subtree.
	transfers []InternalTransfer
}

// The transaction's own frame: an answer that is none, or one that failed where the receipt says it succeeded, is a
// failed trace and never a transaction that moved nothing.
func (root callFrame) moved(receipt *types.Receipt) ([]InternalTransfer, error) {
	switch {
	case root.kind == "" || root.from == "":
		return nil, errors.New("the answer is no call frame")
	case !receiptSucceeded(receipt):
		return nil, nil
	case root.failure != "":
		return nil, fmt.Errorf("the trace of a transaction that succeeded failed: %s", root.failure)
	}
	return root.transfers, nil
}

// The root's path is nil: it is the transaction, whose value is the observation's own.
func readCallFrame(stream *httpclient.JSONStream, frames *traceCounter, path []uint64) (callFrame, error) {
	if len(path) >= maximumCallDepth {
		return callFrame{}, errors.New("call frames nested deeper than the EVM allows")
	}
	if err := frames.next(); err != nil {
		return callFrame{}, err
	}
	var frame callFrame
	var to string
	var value *hexutil.Big
	if err := traceObject(stream, func(key string) error {
		switch key {
		case "type":
			return stream.Decode(&frame.kind)
		case "from":
			return stream.Decode(&frame.from)
		case "to":
			return stream.Decode(&to)
		case "value":
			return stream.Decode(&value)
		case "error":
			return stream.Decode(&frame.failure)
		case "calls":
			child := uint64(0)
			return stream.Array(func() error {
				called, err := readCallFrame(stream, frames, append(slices.Clip(path), child))
				child++
				frame.transfers = append(frame.transfers, called.transfers...)
				return err
			})
		}
		return stream.Skip()
	}); err != nil {
		return callFrame{}, err
	}
	if frame.failure != "" {
		frame.transfers = nil
	} else if transfer, ok := callTransfer(path != nil && (frame.kind == "CALL" || frame.kind == "SELFDESTRUCT"),
		frame.from, to, value, path); ok {
		frame.transfers = append([]InternalTransfer{transfer}, frame.transfers...)
	}
	return frame, nil
}

// Undone if it or an ancestor (traceAddress prefix) errored; block rewards carry no transaction. The list has no
// count, so each transaction needs exactly one root trace: [] or a partial list must not read as no transfers.
func parityTransfers(stream *httpclient.JSONStream, block blockRead, receipts []*types.Receipt) ([][]InternalTransfer, error) {
	return parityTraces(stream, block, receipts, -1)
}

// only >= 0 reads trace_transaction's answer for that transaction of the block alone.
func parityTraces(
	stream *httpclient.JSONStream, block blockRead, receipts []*types.Receipt, only int,
) ([][]InternalTransfer, error) {
	positions := make(map[common.Hash]int, len(block.transactions))
	for index, transaction := range block.transactions {
		positions[transaction.Hash] = index
	}
	type candidate struct {
		index    int
		hash     common.Hash
		address  []uint64
		transfer InternalTransfer
	}
	var candidates []candidate
	roots := make([]int, len(block.transactions))
	errored := make(map[common.Hash][][]uint64)
	var traces traceCounter
	err := readTraceList(stream, func() error {
		i := int(traces)
		if err := traces.next(); err != nil {
			return err
		}
		var trace parityTrace
		if err := stream.Decode(&trace); err != nil {
			return fmt.Errorf("trace %d: %w", i, err)
		}
		if trace.TransactionHash == nil {
			return nil
		}
		hash := *trace.TransactionHash
		index, known := positions[hash]
		if !known || (only >= 0 && index != only) {
			return fmt.Errorf("trace %d is for transaction %s, which is not in the block", i, hash.Hex())
		}
		if trace.TransactionPosition != nil && *trace.TransactionPosition != uint64(index) { //nolint:gosec // G115: a slice index
			return fmt.Errorf("trace %d places transaction %s at %d, block has it at %d", i, hash.Hex(), *trace.TransactionPosition, index)
		}
		// By its hash alone a pool's backend on another fork answers what the transaction moved there.
		if trace.BlockHash != block.hash && (only >= 0 || trace.BlockHash != (common.Hash{})) {
			return fmt.Errorf("trace %d is of block %s, not of %s", i, trace.BlockHash.Hex(), block.hash.Hex())
		}
		if len(trace.TraceAddress) == 0 {
			roots[index]++
			root := callFrame{kind: trace.Type, from: trace.Action.From, failure: trace.Error}
			if _, err := root.moved(receipts[index]); err != nil {
				return fmt.Errorf("trace %d: %w", i, err)
			}
		}
		if trace.Error != "" {
			errored[hash] = append(errored[hash], trace.TraceAddress)
		}
		// The root call's value is the observation's own ValueAtomic.
		if len(trace.TraceAddress) == 0 || !receiptSucceeded(receipts[index]) {
			return nil
		}
		from, to, value := trace.Action.From, trace.Action.To, trace.Action.Value
		if trace.Type == "suicide" {
			from, to, value = trace.Action.Address, trace.Action.RefundAddress, trace.Action.Balance
		}
		if transfer, ok := callTransfer(trace.Type == "call" && trace.Action.CallType == "call" ||
			trace.Type == "suicide", from, to, value, trace.TraceAddress); ok {
			candidates = append(candidates, candidate{index: index, hash: hash, address: trace.TraceAddress, transfer: transfer})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for index, count := range roots {
		if count != 1 && (only < 0 || index == only) {
			return nil, fmt.Errorf("node returned %d root traces for transaction %s", count, block.transactions[index].Hash.Hex())
		}
	}
	transfers := make([][]InternalTransfer, len(block.transactions))
	for _, kept := range candidates {
		if !undone(kept.address, errored[kept.hash]) {
			transfers[kept.index] = append(transfers[kept.index], kept.transfer)
		}
	}
	return transfers, nil
}

func undone(address []uint64, errored [][]uint64) bool {
	for _, failed := range errored {
		if len(failed) <= len(address) && slices.Equal(failed, address[:len(failed)]) {
			return true
		}
	}
	return false
}

// A CALL's value or a SELFDESTRUCT's balance. A CREATE's endowment is not credited: it lands at a new contract, never
// at a wallet's address.
func callTransfer(eligible bool, from, to string, value *hexutil.Big, path []uint64) (InternalTransfer, bool) {
	if !eligible || value == nil || value.ToInt().Sign() <= 0 || strings.EqualFold(from, to) {
		return InternalTransfer{}, false
	}
	return InternalTransfer{
		TracePath: tracePath(path), From: strings.ToLower(from), To: strings.ToLower(to), ValueAtomic: value.ToInt().String(),
	}, true
}

func tracePath(path []uint64) string {
	parts := make([]string, len(path))
	for index, step := range path {
		parts[index] = strconv.FormatUint(step, 10)
	}
	return strings.Join(parts, "_")
}

func receiptSucceeded(receipt *types.Receipt) bool {
	return receipt != nil && receipt.Status == types.ReceiptStatusSuccessful
}
