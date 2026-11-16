package evm

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"fiatless/internal/chainsync/scan"
	"fiatless/pkg/httpclient"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

// Where fiatless evm-untraceable-pass leaves its pass: the metadata of the block before the one it passes.
const UntraceablePassKey = "untraceable_pass"

// A block no node traces whole, read one transaction at a time; the untraced ones keep no internal transfers.
type UntraceablePass struct {
	BlockHash    string              `json:"block_hash"`
	TraceMethod  string              `json:"trace_method"`
	Transactions []PassedTransaction `json:"transactions"`
}

type PassedTransaction struct {
	Hash      string             `json:"hash"`
	Transfers []InternalTransfer `json:"transfers,omitempty"`
	// What the node answered its own trace; set only on a transaction passed untraced.
	Failure string `json:"failure,omitempty"`
}

// The runtime sets it every run from the block the scanner holds; nil clears it.
func (s *RPCSource) PassUntraceable(pass *UntraceablePass) {
	s.untraceable.Store(pass)
}

func (s *RPCSource) passedTransfers(block blockRead, receipts []*types.Receipt) ([][]InternalTransfer, traceMode, bool, error) {
	pass := s.untraceable.Load()
	if pass == nil || pass.BlockHash != canonicalHash(block.hash) {
		return nil, traceModeUnknown, false, nil
	}
	mode := traceModeOf(pass.TraceMethod)
	if len(pass.Transactions) != len(block.transactions) || mode == traceModeUnknown {
		return nil, mode, true, fmt.Errorf("the untraceable pass names %d transactions read with %q, the block holds %d",
			len(pass.Transactions), pass.TraceMethod, len(block.transactions))
	}
	transfers := make([][]InternalTransfer, len(block.transactions))
	for index, passed := range pass.Transactions {
		if passed.Hash != canonicalHash(block.transactions[index].Hash) {
			return nil, mode, true, fmt.Errorf("the untraceable pass names transaction %s at %d, the block holds %s",
				passed.Hash, index, canonicalHash(block.transactions[index].Hash))
		}
		if len(passed.Transfers) > 0 && (passed.Failure != "" || !receiptSucceeded(receipts[index])) {
			return nil, mode, true, fmt.Errorf("the untraceable pass moves value in transaction %s, untraced or reverted",
				passed.Hash)
		}
		transfers[index] = passed.Transfers
	}
	return transfers, mode, true, nil
}

// For fiatless evm-untraceable-pass: the block with each transaction traced alone by the network's method. Every
// transaction must trace but the untraced, whose own trace must fail, asked last as it may take the node down; they
// keep no internal transfers. Each trace runs through try, which bounds it.
func (s *RPCSource) TraceEachTransaction(
	ctx context.Context, position uint64, untraced []common.Hash,
	try func(ctx context.Context, untraced bool, trace func(context.Context) error) error,
) (scan.BlockEnvelope[Observation], UntraceablePass, error) {
	var pass UntraceablePass
	block, err := s.readBlock(ctx, position)
	if err != nil {
		return scan.BlockEnvelope[Observation]{}, pass, fmt.Errorf("read EVM block %d: %w", position, namedHistoryError(err))
	}
	receipts, rollup, err := s.blockReceipts(ctx, position, block)
	if err != nil {
		return scan.BlockEnvelope[Observation]{}, pass, fmt.Errorf("read EVM block %d receipts: %w", position,
			namedHistoryError(err))
	}
	raw, ok := s.rpc.(RawRPC)
	if !ok {
		return scan.BlockEnvelope[Observation]{}, pass, errors.New("the node client makes no raw JSON-RPC calls")
	}
	mode := s.currentTraceMode()
	known := mode == traceModeCallTracer || mode == traceModeParity
	if !known {
		mode = traceModeCallTracer
	}
	skip := make(map[common.Hash]bool, len(untraced))
	for _, hash := range untraced {
		skip[hash] = true
	}
	pass = UntraceablePass{BlockHash: canonicalHash(block.hash),
		Transactions: make([]PassedTransaction, len(block.transactions))}
	transfers := make([][]InternalTransfer, len(block.transactions))
	for _, last := range []bool{false, true} {
		for index, transaction := range block.transactions {
			if skip[transaction.Hash] != last {
				continue
			}
			pass.Transactions[index].Hash = canonicalHash(transaction.Hash)
			var moved []InternalTransfer
			err := try(ctx, last, func(ctx context.Context) (err error) {
				moved, err = s.traceTransaction(ctx, raw, mode, index, block, receipts)
				// A network with no method recorded yet is read with trace_transaction where the node has no debug_.
				if !known && answerOf(err, "debug_traceTransaction") == answerMissing {
					mode = traceModeParity
					moved, err = s.traceTransaction(ctx, raw, mode, index, block, receipts)
				}
				return err
			})
			known = known || err == nil
			switch {
			case !last && err != nil:
				return scan.BlockEnvelope[Observation]{}, pass, fmt.Errorf("trace transaction %d %s of EVM block %d: %w",
					index, transaction.Hash.Hex(), position, namedTraceError(err))
			case last && err == nil:
				return scan.BlockEnvelope[Observation]{}, pass, fmt.Errorf("transaction %d %s of EVM block %d traces "+
					"alone", index, transaction.Hash.Hex(), position)
			case last && answerOf(err, transactionTraceMethod(mode)) != answerFailed:
				return scan.BlockEnvelope[Observation]{}, pass, fmt.Errorf("the node refuses %s for transaction %d %s "+
					"of EVM block %d, which says nothing of the transaction: %w", transactionTraceMethod(mode), index,
					transaction.Hash.Hex(), position, err)
			case last:
				failure := err.Error()
				if len(failure) > 300 {
					failure = strings.ToValidUTF8(failure[:300], "") + "..."
				}
				pass.Transactions[index].Failure = failure
			default:
				pass.Transactions[index].Transfers, transfers[index] = moved, moved
			}
			delete(skip, transaction.Hash)
		}
	}
	if len(skip) > 0 {
		return scan.BlockEnvelope[Observation]{}, pass, fmt.Errorf("EVM block %d %s does not hold every transaction "+
			"named untraced: %v", position, canonicalHash(block.hash), untraced)
	}
	pass.TraceMethod = mode.method()
	envelope, err := s.envelope(position, block, receipts, rollup, transfers, mode)
	return envelope, pass, err
}

// The method that traces one transaction alone on a network whose blocks trace with blockMethod.
func TransactionTraceMethod(blockMethod string) string {
	return transactionTraceMethod(traceModeOf(blockMethod))
}

func transactionTraceMethod(mode traceMode) string {
	if mode == traceModeParity {
		return "trace_transaction"
	}
	return "debug_traceTransaction"
}

func (s *RPCSource) traceTransaction(
	ctx context.Context, raw RawRPC, mode traceMode, index int, block blockRead, receipts []*types.Receipt,
) ([]InternalTransfer, error) {
	hash := block.transactions[index].Hash
	var moved []InternalTransfer
	if mode == traceModeParity {
		err := s.traceCall(ctx, raw, transactionTraceMethod(mode), []any{hash}, func(stream *httpclient.JSONStream) error {
			found, err := parityTraces(stream, block, receipts, index)
			if err == nil {
				moved = found[index]
			}
			return err
		})
		return moved, err
	}
	err := s.traceCall(ctx, raw, transactionTraceMethod(mode), []any{hash, map[string]any{"tracer": "callTracer"}},
		func(stream *httpclient.JSONStream) (err error) {
			var frames traceCounter
			moved, err = callFrameTransfers(stream, &frames, nil)
			return err
		})
	if err != nil || !receiptSucceeded(receipts[index]) {
		return nil, err
	}
	return moved, nil
}
