package evm

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
)

// InternalTransfer is one native value transfer made by a CALL below the
// transaction's root call, as the node's own trace reports it. TracePath is
// the call's position in the call tree ("3", "2_0_4_0"): the same numbering
// the historical trace stream uses, so both name one event.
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
	traceModeNone                 // neither; internal transfers are not credited and the source said so once
)

// callFrame is geth's callTracer frame, reduced to what decides a transfer.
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

// parityTrace is one flat trace_block entry.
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

// blockInternalTransfers returns, per transaction, the internal transfers of
// the block's successful transactions, or nil when the node cannot trace.
//
// The first block read probes debug_traceBlockByNumber, then trace_block; a
// node with neither is logged once and read without traces from then on.
// Once a method has answered, its later failures are errors: dropping traces
// on a bad day would credit a deposit or not depending on latency.
func (s *RPCSource) blockInternalTransfers(
	ctx context.Context, position uint64, block blockRead, receipts []*types.Receipt,
) ([][]InternalTransfer, error) {
	raw, ok := s.rpc.(RawRPC)
	if !ok {
		return nil, nil
	}
	switch mode := s.currentTraceMode(); mode {
	case traceModeNone:
		return nil, nil
	case traceModeUnknown:
		transfers, callTracerErr := s.traceBlock(ctx, raw, traceModeCallTracer, position, block, receipts)
		if callTracerErr == nil {
			s.setTraceMode(traceModeCallTracer)
			return transfers, nil
		}
		if !isUnsupportedMethod(callTracerErr) {
			return nil, callTracerErr
		}
		transfers, parityErr := s.traceBlock(ctx, raw, traceModeParity, position, block, receipts)
		if parityErr == nil {
			s.setTraceMode(traceModeParity)
			return transfers, nil
		}
		if !isUnsupportedMethod(parityErr) {
			return nil, parityErr
		}
		s.disableTraces(callTracerErr, parityErr)
		return nil, nil
	default:
		return s.traceBlock(ctx, raw, mode, position, block, receipts)
	}
}

func (s *RPCSource) currentTraceMode() traceMode {
	s.capabilityMu.Lock()
	defer s.capabilityMu.Unlock()
	return s.traceMode
}

func (s *RPCSource) setTraceMode(mode traceMode) {
	s.capabilityMu.Lock()
	defer s.capabilityMu.Unlock()
	if s.traceMode == traceModeUnknown {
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
	s.logger.Warn("EVM node exposes no trace method; native value sent to deposit wallets from contracts will not be credited on this chain",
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

// callTracerTransfers walks one callTracer result per transaction. The
// result array is in block order; a txHash, where the node reports one, must
// agree with the block.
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

// parityTransfers reads trace_block's flat list. A trace is undone when it
// or any ancestor errored; ancestors are the traces of the same transaction
// whose address is a prefix of its own. Entries without a transaction (block
// rewards) are skipped; an entry naming a transaction the block does not
// hold is an error.
func parityTransfers(traces []parityTrace, block blockRead, receipts []*types.Receipt) ([][]InternalTransfer, error) {
	positions := make(map[common.Hash]int, len(block.transactions))
	for index, transaction := range block.transactions {
		positions[transaction.Hash] = index
	}
	errored := make(map[common.Hash][][]uint64)
	for _, trace := range traces {
		if trace.TransactionHash != nil && trace.Error != "" {
			errored[*trace.TransactionHash] = append(errored[*trace.TransactionHash], trace.TraceAddress)
		}
	}
	transfers := make([][]InternalTransfer, len(block.transactions))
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

// callTransfer keeps a frame only when value actually moved between two
// accounts: a CALL that did not revert (nor any ancestor), with a positive
// value, to another address. A contract calling itself with value moves
// nothing (Polygon 93117280 and Ethereum 25894910 both carry such frames),
// and a value under a reverted ancestor was undone.
//
// ponytail: SELFDESTRUCT/suicide beneficiaries and CREATE endowments are not
// transfers here; add a frame type when a deposit wallet receives one.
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
