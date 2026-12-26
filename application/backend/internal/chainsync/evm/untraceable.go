package evm

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/httpclient"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
)

const (
	// How often a call that fails within traceAtOnce is made in all: a pool's next answer may come from a well node.
	traceAsks   = 10
	traceAtOnce = time.Second
	// The blocks above a block from which its transactions are traced alone, where the network's count is higher.
	traceAloneDepth = 12
	// So many failures and not one trace are the node's rather than an outsider's block: its operator gets an hour more.
	traceNodesOwn = 10
)

// What lies between the rounds in which a block's failing transactions are asked, and what only traceNodesOwn waits out.
var (
	traceRoundPauses    = []time.Duration{30 * time.Second, time.Minute}
	traceNodesOwnPauses = append(slices.Clone(traceRoundPauses), 20*time.Minute, 40*time.Minute)
)

// A run that ended before every transaction of the block was traced, or between two rounds.
var ErrTracingAlone = errors.New("its transactions are traced one at a time, over several runs")

// A block that does not trace whole, read one transaction at a time. One block at most is kept, in memory: a restart
// or another block begins again.
type aloneRead struct {
	hash common.Hash
	mode traceMode
	// What each traced one moved, by its index in the block, and the first of them.
	moved map[int][]InternalTransfer
	first int
	// This round's, by index: those still to ask, the cheapest first, and those that failed.
	queue, failed []int
	round         int
	until         time.Time
	// The queue's first failed, and counts once the node answers the test call.
	pending bool
	// Since the last growing pause a transaction was traced or counted.
	progressed bool
}

func newAloneRead(hash common.Hash, mode traceMode, receipts []*types.Receipt) *aloneRead {
	alone := &aloneRead{hash: hash, mode: mode, moved: map[int][]InternalTransfer{}}
	for index, receipt := range receipts {
		// A reverted one moved nothing.
		if receiptSucceeded(receipt) {
			alone.queue = append(alone.queue, index)
		}
	}
	slices.SortStableFunc(alone.queue, func(x, y int) int { return cmp.Compare(receipts[x].GasUsed, receipts[y].GasUsed) })
	return alone
}

// What was traced stays true of the block; the others get their three rounds again.
func (a *aloneRead) forgetFailures() {
	a.queue, a.failed, a.round, a.pending = append(a.queue, a.failed...), nil, 0, false
}

func (a *aloneRead) goesOn(why string) error {
	return fmt.Errorf("%w: %d traced; %s", ErrTracingAlone, len(a.moved), why)
}

// The node answers a test call, then each transaction is traced alone, and one that fails counts once the node answers
// the test call again: no failure is the node's. Nil once every one traced or failed in three such rounds.
// debug_traceTransaction's answer names no block: a pool's node that stays on an orphaned one would answer what the
// transaction moved there, and no network is to be trusted to such a node.
func (s *RPCSource) traceAlone(
	ctx context.Context, raw RawRPC, alone *aloneRead, position uint64, block blockRead, receipts []*types.Receipt,
) (err error) {
	began := s.clock()
	// No transaction was asked in this run yet.
	fresh := true
	ask := func(call func() error) (err error) {
		asked := s.clock()
		for range traceAsks {
			last := s.clock()
			if err = call(); err == nil || limited(err) || ctx.Err() != nil || s.clock().Sub(last) >= traceAtOnce {
				break
			}
		}
		// What the run's end cut failed only as the run's first transaction, with most of the run to itself; any other is
		// the next run's first.
		if err != nil && ctx.Err() != nil && (!fresh || 2*asked.Sub(began) > s.clock().Sub(began)) {
			return alone.goesOn("the run ended before the next answer")
		}
		return err
	}
	trace := func(index int) error {
		return ask(func() error {
			moved, err := s.traceTransaction(ctx, raw, alone.mode, index, block, receipts)
			if err == nil {
				alone.moved[index] = moved
			}
			return err
		})
	}
	var noTestCall error
	prove := func() error {
		err := ask(func() error { return s.testTrace(ctx, raw, alone.mode, position) })
		if answerOf(err, "") != answerFailed {
			// The plan lacks the call alone: the first that traced is asked in its place.
			if noTestCall, err = err, nil; len(alone.moved) > 0 {
				err = trace(alone.first)
			}
		}
		if missingState(err) {
			alone.forgetFailures()
		}
		if err == nil && alone.pending {
			alone.queue, alone.failed = alone.queue[1:], append(alone.failed, alone.queue[0])
			alone.pending, alone.progressed = false, true
		}
		return err
	}
	if len(alone.queue) > 0 {
		err = prove()
	}
	for err == nil && len(alone.queue) > 0 {
		index := alone.queue[0]
		err = trace(index)
		fresh = false
		switch {
		case err == nil:
			alone.queue, alone.progressed = alone.queue[1:], true
			if len(alone.moved) == 1 {
				if alone.first = index; noTestCall != nil {
					// The node's first answer: nothing before it says whose the failures were.
					alone.forgetFailures()
				}
			}
		// A refusal is the method's, but where others of the block traced by it.
		case !errors.Is(err, ErrTracingAlone) && !missingState(err) && !limited(err) &&
			(answerOf(err, "") == answerFailed || len(alone.moved) > 0):
			alone.pending = true
			err = prove()
		}
	}
	pauses := traceRoundPauses
	if len(alone.moved) == 0 && len(alone.failed) >= traceNodesOwn {
		pauses = traceNodesOwnPauses
	}
	switch {
	case err != nil || len(alone.failed) == 0:
	case len(alone.moved) == 0 && noTestCall != nil:
		alone.forgetFailures()
		alone.progressed = false
		return fmt.Errorf("no transaction of the block traces alone, and the node's plan lacks the test call: %v", noTestCall)
	case alone.round < len(pauses):
		alone.until = s.clock().Add(pauses[alone.round])
		alone.queue, alone.failed, alone.round = alone.failed, nil, alone.round+1
		return alone.goesOn(fmt.Sprintf("%d fail and are asked again from %s", len(alone.queue),
			alone.until.UTC().Format(time.RFC3339)))
	}
	return err
}

// An empty call from nobody to nobody, traced on the state the block's own trace begins from: no sender has a say in
// it, and to another nobody each time, so no cache holds its answer. The parent by its number, for Besu's trace_call
// reads no hash.
func (s *RPCSource) testTrace(ctx context.Context, raw RawRPC, mode traceMode, position uint64) error {
	var nobody common.Address
	_, _ = rand.Read(nobody[:])
	call := map[string]any{"from": common.Address{}, "to": nobody}
	parent := hexutil.EncodeUint64(position - 1)
	method, args := "debug_traceCall", []any{call, parent, map[string]any{"tracer": "callTracer"}}
	if mode == traceModeParity {
		method, args = "trace_call", []any{call, []string{"trace"}, parent}
	}
	return s.traceCall(ctx, raw, method, args, func(stream *httpclient.JSONStream) error {
		var result json.RawMessage
		if err := stream.Decode(&result); err != nil {
			return err
		}
		type frame struct{ Type, Error string }
		// callTracer answers its one frame, trace_call a list of them.
		var answer struct {
			frame
			Trace []frame
		}
		if err := decodeResult(result, &answer); err != nil {
			return err
		}
		if len(answer.Trace) > 0 {
			answer.frame = answer.Trace[0]
		}
		if answer.Type == "" || answer.Error != "" {
			return fmt.Errorf("the test call has no trace: %q", answer.Error)
		}
		return nil
	})
}

// The block's transfers with the untraced ones' left out, unless a read before a reorg stored them.
func (s *RPCSource) readAlone(
	ctx context.Context, alone *aloneRead, position uint64, block blockRead,
) ([][]InternalTransfer, error) {
	transfers := make([][]InternalTransfer, len(block.transactions))
	for index, moved := range alone.moved {
		transfers[index] = moved
	}
	var lost []string
	for _, index := range slices.Sorted(slices.Values(alone.failed)) {
		hash := canonicalHash(block.transactions[index].Hash)
		if s.storedTransfers != nil {
			stored, err := s.storedTransfers(ctx, canonicalHash(block.hash), hash)
			if err != nil {
				return nil, fmt.Errorf("read the stored internal transfers of %s: %w", hash, err)
			}
			if len(stored) > 0 {
				transfers[index] = stored
				continue
			}
		}
		lost = append(lost, hash)
	}
	if len(lost) > 0 {
		if s.recordUntraced != nil {
			if err := s.recordUntraced(ctx, position, canonicalHash(block.hash), lost); err != nil {
				return nil, fmt.Errorf("record the transactions read without their internal transfers: %w", err)
			}
		}
		s.logger.Warn("the node answers its test calls and fails the traces of these transactions of the block, so they "+
			"are read without their internal transfers: coins a contract sent inside them to an address of this deployment "+
			"show as a deposit gap, for a person to credit "+
			"(see https://fiatless.devforth.io/operate/connect/evm-nodes#untraceable-block)",
			"chain_id", s.chainID.String(), "block", position, "txs", lost)
	}
	return transfers, nil
}

// What a provider answers about its plan's limits.
var limitPhrases = []string{
	"rate limit", "request limit", "too many requests", "quota", "credits", "compute units", "throttl",
}

// A limit says nothing of the transaction, and asking on spends more of it. HTTP 403 reads as a refused method.
func limited(err error) bool {
	var status interface{ HTTPStatusCode() int }
	if errors.As(err, &status) {
		return status.HTTPStatusCode() == http.StatusTooManyRequests || status.HTTPStatusCode() == http.StatusUnauthorized
	}
	if answer, ok := errors.AsType[gethrpc.Error](err); ok &&
		(answer.ErrorCode() == -32005 || answer.ErrorCode() == http.StatusTooManyRequests) {
		return true
	}
	message := strings.ToLower(err.Error())
	return slices.ContainsFunc(limitPhrases, func(phrase string) bool { return strings.Contains(message, phrase) })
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
			root, err := readCallFrame(stream, new(traceCounter), nil)
			if err == nil {
				moved, err = root.moved(receipts[index])
			}
			return err
		})
	return moved, err
}
