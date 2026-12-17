package evm

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/httpclient"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

// Where fiatless evm-untraceable-pass leaves its pass: the metadata of the block before the one it passes.
const UntraceablePassKey = "untraceable_pass"

// Beside it, the passes of the blocks after that one when the door passed a run.
const UntraceableRunKey = "untraceable_run"

// The most blocks one pass covers: the runtime reads passes left this far behind its next block.
const MaximumUntraceableRun = 16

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

// The runtime sets them every run from the blocks behind the scanner's next; none clears them. One there is what every
// process, a new one included, knows of a run its node may not trace: prefetches ask no trace until the step's does.
func (s *RPCSource) PassUntraceable(passes ...*UntraceablePass) {
	s.untraceable.Store(&passes)
	for _, pass := range passes {
		if pass != nil {
			s.traceBackoff.leaveToTheStep()
			return
		}
	}
}

func (s *RPCSource) passedTransfers(block blockRead, receipts []*types.Receipt) ([][]InternalTransfer, traceMode, bool, error) {
	var pass *UntraceablePass
	if passes := s.untraceable.Load(); passes != nil {
		for _, candidate := range *passes {
			if candidate != nil && candidate.BlockHash == canonicalHash(block.hash) {
				pass = candidate
			}
		}
	}
	if pass == nil {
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

// For fiatless evm-untraceable-pass: count blocks from position, each following the one before it, with each
// transaction traced alone by the network's method. Every transaction must trace but the untraced, whose own trace
// must fail, asked after every other of the run as it may take the node down; they keep no internal transfers. Each
// trace runs through try, which bounds it.
func (s *RPCSource) TraceEachTransaction(
	ctx context.Context, position uint64, count int, untraced []common.Hash,
	try func(ctx context.Context, untraced bool, trace func(context.Context) error) error,
) ([]scan.BlockEnvelope[Observation], []UntraceablePass, error) {
	if count < 1 || count > MaximumUntraceableRun {
		return nil, nil, fmt.Errorf("a pass covers from 1 to %d blocks, not %d", MaximumUntraceableRun, count)
	}
	type read struct {
		block    blockRead
		receipts []*types.Receipt
		rollup   []rollupReceiptFields
	}
	reads := make([]read, count)
	for offset := range reads {
		at := position + uint64(offset)
		block, err := s.readBlock(ctx, at)
		if err != nil {
			return nil, nil, fmt.Errorf("read EVM block %d: %w", at, namedHistoryError(err))
		}
		if offset > 0 && block.parentHash != reads[offset-1].block.hash {
			return nil, nil, fmt.Errorf("EVM block %d follows %s, not block %d %s: the node changed chains while the "+
				"run was read", at, canonicalHash(block.parentHash), at-1, canonicalHash(reads[offset-1].block.hash))
		}
		receipts, rollup, err := s.blockReceipts(ctx, block)
		if err != nil {
			return nil, nil, fmt.Errorf("read EVM block %d receipts: %w", at, namedHistoryError(err))
		}
		reads[offset] = read{block: block, receipts: receipts, rollup: rollup}
	}
	raw, ok := s.rpc.(RawRPC)
	if !ok {
		return nil, nil, errors.New("the node client makes no raw JSON-RPC calls")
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
	passes := make([]UntraceablePass, count)
	transfers := make([][][]InternalTransfer, count)
	for offset, read := range reads {
		passes[offset] = UntraceablePass{BlockHash: canonicalHash(read.block.hash),
			Transactions: make([]PassedTransaction, len(read.block.transactions))}
		transfers[offset] = make([][]InternalTransfer, len(read.block.transactions))
	}
	for _, last := range []bool{false, true} {
		for offset, read := range reads {
			at, pass := position+uint64(offset), &passes[offset]
			for index, transaction := range read.block.transactions {
				if skip[transaction.Hash] != last {
					continue
				}
				pass.Transactions[index].Hash = canonicalHash(transaction.Hash)
				var moved []InternalTransfer
				err := try(ctx, last, func(ctx context.Context) (err error) {
					moved, err = s.traceTransaction(ctx, raw, mode, index, read.block, read.receipts)
					// A network with no method recorded yet is read with trace_transaction where the node has no debug_.
					if !known && answerOf(err, "debug_traceTransaction") == answerMissing {
						mode = traceModeParity
						moved, err = s.traceTransaction(ctx, raw, mode, index, read.block, read.receipts)
					}
					return err
				})
				known = known || err == nil
				switch {
				case !last && err != nil:
					return nil, nil, fmt.Errorf("trace transaction %d %s of EVM block %d: %w",
						index, transaction.Hash.Hex(), at, namedTraceError(err))
				case last && err == nil:
					return nil, nil, fmt.Errorf("transaction %d %s of EVM block %d traces alone", index,
						transaction.Hash.Hex(), at)
				case last && answerOf(err, transactionTraceMethod(mode)) != answerFailed:
					return nil, nil, fmt.Errorf("the node refuses %s for transaction %d %s of EVM block %d, which "+
						"says nothing of the transaction: %w", transactionTraceMethod(mode), index,
						transaction.Hash.Hex(), at, err)
				case last:
					failure := err.Error()
					if len(failure) > 300 {
						failure = strings.ToValidUTF8(failure[:300], "") + "..."
					}
					pass.Transactions[index].Failure = failure
				default:
					pass.Transactions[index].Transfers, transfers[offset][index] = moved, moved
				}
				delete(skip, transaction.Hash)
			}
		}
	}
	if len(skip) > 0 {
		return nil, nil, fmt.Errorf("the run of EVM blocks %d to %d does not hold every transaction named untraced: %v",
			position, position+uint64(count)-1, untraced)
	}
	envelopes := make([]scan.BlockEnvelope[Observation], count)
	for offset, read := range reads {
		passes[offset].TraceMethod = mode.method()
		envelope, err := s.envelope(position+uint64(offset), read.block, read.receipts, read.rollup,
			transfers[offset], mode)
		if err != nil {
			return nil, nil, err
		}
		envelopes[offset] = envelope
	}
	return envelopes, passes, nil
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
