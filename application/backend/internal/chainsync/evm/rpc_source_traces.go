package evm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"fiatless/internal/chainsync/scan"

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
	traceModeNone                 // both reported missing: kept on testnet, asked again each block under RequireTraces
)

type callFrame struct {
	Type  string       `json:"type"`
	From  string       `json:"from"`
	To    string       `json:"to"`
	Value *hexutil.Big `json:"value"`
	Error string       `json:"error"`
	Calls []callFrame  `json:"calls"`
}

type callTracerEntry struct {
	TxHash *common.Hash `json:"txHash"`
	Result callFrame    `json:"result"`
	Error  string       `json:"error"`
}

type parityTrace struct {
	Type   string `json:"type"`
	Action struct {
		CallType string       `json:"callType"`
		From     string       `json:"from"`
		To       string       `json:"to"`
		Value    *hexutil.Big `json:"value"`
	} `json:"action"`
	Error               string       `json:"error"`
	TraceAddress        []uint64     `json:"traceAddress"`
	TransactionHash     *common.Hash `json:"transactionHash"`
	TransactionPosition *uint64      `json:"transactionPosition"`
}

// Scanner failure reasons for a node that cannot trace a block; each retries the block, never skips it.
const (
	// Past a full node's state window (~128 blocks) every trace fails until the node keeps more state.
	NodeStateUnavailable = "evm_node_state_unavailable"
	// Only where RPCSourceConfig.RequireTraces holds (mainnet); elsewhere such a node credits without traces.
	NodeNoTraceMethod = "evm_node_no_trace_method"
	// A trace refused without the method named as missing (a bare HTTP 403, a gateway's 404); decides nothing.
	NodeTraceRefused = "evm_node_trace_refused"
)

var ErrNoTraceMethod = errors.New("the node answers neither debug_traceBlockByNumber nor trace_block")

// Collected from real nodes on 2026-09-30, plus geth's path-scheme wording, which also says "not available".
var missingStatePhrases = []string{
	"missing trie node",        // geth hash scheme, bsc
	"historical state",         // geth: "historical state not available in path scheme yet", "required historical state unavailable"
	"is pruned",                // reth: "state at block #N is pruned"
	"unknown state",            // drpc: "Unknown state. First available state is 1"
	"archive requests require", // publicnode: "Archive requests require a personal token"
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
	if missingState(err) {
		return &scan.ReadFailure{Reason: NodeStateUnavailable, Err: err}
	}
	// A known method now answering missing or refused waits under the name a restart gives it; "" matches any method.
	if answerOf(err, "") != answerFailed {
		return &scan.ReadFailure{Reason: NodeTraceRefused, Err: err}
	}
	return err
}

// Once a trace method answered, its later failures are errors, or crediting depends on latency.
func (s *RPCSource) blockInternalTransfers(
	ctx context.Context, position uint64, block blockRead, receipts []*types.Receipt,
) ([][]InternalTransfer, error) {
	// No transactions, no internal transfers; some nodes hang tracing such a block.
	if len(block.transactions) == 0 {
		return nil, nil
	}
	raw, ok := s.rpc.(RawRPC)
	if !ok {
		return nil, s.withoutTraces()
	}
	switch mode := s.currentTraceMode(); mode {
	case traceModeCallTracer, traceModeParity:
		transfers, err := s.traceBlock(ctx, raw, mode, position, block, receipts)
		return transfers, namedTraceError(err)
	case traceModeNone:
		// RequireTraces never stops asking: a node that gains a method is read from the next cycle.
		if !s.requireTraces {
			return nil, nil
		}
	}
	transfers, callTracerErr := s.traceBlock(ctx, raw, traceModeCallTracer, position, block, receipts)
	if callTracerErr == nil {
		s.setTraceMode(traceModeCallTracer)
		return transfers, nil
	}
	if answerOf(callTracerErr, "debug_traceBlockByNumber") == answerFailed {
		return nil, namedTraceError(callTracerErr)
	}
	transfers, parityErr := s.traceBlock(ctx, raw, traceModeParity, position, block, receipts)
	if parityErr == nil {
		s.setTraceMode(traceModeParity)
		return transfers, nil
	}
	if answerOf(parityErr, "trace_block") == answerFailed {
		return nil, namedTraceError(parityErr)
	}
	if !lacksBothTraceMethods(callTracerErr, parityErr) {
		return nil, &scan.ReadFailure{Reason: NodeTraceRefused, Err: fmt.Errorf("%w; %w", callTracerErr, parityErr)}
	}
	s.disableTraces(callTracerErr, parityErr)
	return nil, s.withoutTraces()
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
		s.disableTraces(errors.New("no raw JSON-RPC client"), errors.New("no raw JSON-RPC client"))
		return
	}
	if s.currentTraceMode() != traceModeUnknown {
		return
	}
	probe := func(method string, args ...any) error {
		var payload json.RawMessage
		if err := raw.CallContext(ctx, &payload, method, args...); err != nil {
			return fmt.Errorf("%s: %w", method, err)
		}
		var entries []json.RawMessage
		if err := decodeResult(payload, &entries); err != nil {
			return fmt.Errorf("%s: %w", method, err)
		}
		return nil
	}
	block := hexutil.EncodeUint64(position)
	callTracerErr := probe("debug_traceBlockByNumber", block, map[string]any{"tracer": "callTracer"})
	if callTracerErr == nil {
		s.setTraceMode(traceModeCallTracer)
		return
	}
	if answerOf(callTracerErr, "debug_traceBlockByNumber") == answerFailed {
		return
	}
	parityErr := probe("trace_block", block)
	if parityErr == nil {
		s.setTraceMode(traceModeParity)
		return
	}
	if lacksBothTraceMethods(callTracerErr, parityErr) {
		s.disableTraces(callTracerErr, parityErr)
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

func (s *RPCSource) setTraceMode(mode traceMode) {
	s.capabilityMu.Lock()
	defer s.capabilityMu.Unlock()
	if s.traceMode == traceModeUnknown || s.traceMode == traceModeNone {
		s.traceMode = mode
	}
}

func (s *RPCSource) disableTraces(callTracerErr, parityErr error) {
	s.capabilityMu.Lock()
	defer s.capabilityMu.Unlock()
	if s.traceMode != traceModeUnknown {
		return
	}
	s.traceMode = traceModeNone
	consequence := "native value sent to deposit wallets from contracts will not be credited on this chain"
	if s.requireTraces {
		consequence = "no block with transactions is committed until it answers one"
	}
	s.logger.Warn("EVM node exposes no trace method; "+consequence,
		"chain_id", s.chainID.String(),
		"debug_traceBlockByNumber", callTracerErr.Error(),
		"trace_block", parityErr.Error())
}

func (s *RPCSource) traceBlock(
	ctx context.Context, raw RawRPC, mode traceMode, position uint64, block blockRead, receipts []*types.Receipt,
) ([][]InternalTransfer, error) {
	var payload json.RawMessage
	switch mode {
	case traceModeCallTracer:
		if err := raw.CallContext(ctx, &payload, "debug_traceBlockByNumber", hexutil.EncodeUint64(position), map[string]any{"tracer": "callTracer"}); err != nil {
			return nil, fmt.Errorf("debug_traceBlockByNumber: %w", err)
		}
		var entries []callTracerEntry
		if err := decodeResult(payload, &entries); err != nil {
			return nil, fmt.Errorf("debug_traceBlockByNumber: %w", err)
		}
		return callTracerTransfers(entries, block, receipts)
	case traceModeParity:
		if err := raw.CallContext(ctx, &payload, "trace_block", hexutil.EncodeUint64(position)); err != nil {
			return nil, fmt.Errorf("trace_block: %w", err)
		}
		var traces []parityTrace
		if err := decodeResult(payload, &traces); err != nil {
			return nil, fmt.Errorf("trace_block: %w", err)
		}
		return parityTransfers(traces, block, receipts)
	}
	return nil, fmt.Errorf("unknown trace mode %d", mode)
}

func callTracerTransfers(entries []callTracerEntry, block blockRead, receipts []*types.Receipt) ([][]InternalTransfer, error) {
	if len(entries) != len(block.transactions) {
		return nil, fmt.Errorf("node returned %d traces for %d transactions", len(entries), len(block.transactions))
	}
	transfers := make([][]InternalTransfer, len(block.transactions))
	for index, entry := range entries {
		if entry.Error != "" {
			return nil, fmt.Errorf("trace %d: %s", index, entry.Error)
		}
		if entry.TxHash != nil && *entry.TxHash != block.transactions[index].Hash {
			return nil, fmt.Errorf("trace %d is for transaction %s, block has %s", index, entry.TxHash.Hex(), block.transactions[index].Hash.Hex())
		}
		if !receiptSucceeded(receipts[index]) {
			continue
		}
		var found []InternalTransfer
		collectCallTransfers(entry.Result, nil, entry.Result.Error != "", &found)
		transfers[index] = found
	}
	return transfers, nil
}

func collectCallTransfers(frame callFrame, path []uint64, reverted bool, out *[]InternalTransfer) {
	for index, child := range frame.Calls {
		childPath := append(path[:len(path):len(path)], uint64(index))
		childReverted := reverted || child.Error != ""
		if transfer, ok := callTransfer(child.Type == "CALL" && !childReverted, child.From, child.To, child.Value, childPath); ok {
			*out = append(*out, transfer)
		}
		collectCallTransfers(child, childPath, childReverted, out)
	}
}

// Undone if it or an ancestor (traceAddress prefix) errored; block rewards carry no transaction. The list has no
// count, so each transaction needs exactly one root trace: [] or a partial list must not read as no transfers.
func parityTransfers(traces []parityTrace, block blockRead, receipts []*types.Receipt) ([][]InternalTransfer, error) {
	positions := make(map[common.Hash]int, len(block.transactions))
	for index, transaction := range block.transactions {
		positions[transaction.Hash] = index
	}
	roots := make([]int, len(block.transactions))
	errored := make(map[common.Hash][][]uint64)
	for i, trace := range traces {
		if trace.TransactionHash == nil {
			continue
		}
		index, known := positions[*trace.TransactionHash]
		if !known {
			return nil, fmt.Errorf("trace %d is for transaction %s, which is not in the block", i, trace.TransactionHash.Hex())
		}
		if trace.TransactionPosition != nil && *trace.TransactionPosition != uint64(index) {
			return nil, fmt.Errorf("trace %d places transaction %s at %d, block has it at %d", i, trace.TransactionHash.Hex(), *trace.TransactionPosition, index)
		}
		if len(trace.TraceAddress) == 0 {
			roots[index]++
		}
		if trace.Error != "" {
			errored[*trace.TransactionHash] = append(errored[*trace.TransactionHash], trace.TraceAddress)
		}
	}
	for index, count := range roots {
		if count != 1 {
			return nil, fmt.Errorf("node returned %d root traces for transaction %s", count, block.transactions[index].Hash.Hex())
		}
	}
	transfers := make([][]InternalTransfer, len(block.transactions))
	for _, trace := range traces {
		if trace.TransactionHash == nil {
			continue
		}
		index := positions[*trace.TransactionHash]
		// The root call's value is the observation's own ValueAtomic.
		if len(trace.TraceAddress) == 0 || !receiptSucceeded(receipts[index]) {
			continue
		}
		eligible := trace.Type == "call" && trace.Action.CallType == "call" && !undone(trace.TraceAddress, errored[*trace.TransactionHash])
		if transfer, ok := callTransfer(eligible, trace.Action.From, trace.Action.To, trace.Action.Value, trace.TraceAddress); ok {
			transfers[index] = append(transfers[index], transfer)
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

// SELFDESTRUCT beneficiaries and CREATE endowments are not credited; add them if a wallet gets one.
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
