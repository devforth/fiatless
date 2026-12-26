package evm

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

// From a block's second failed trace in a row, a pause doubling to its ceiling: that trace may take its node down.
const (
	TraceRetryFirst   = time.Minute
	TraceRetryCeiling = 15 * time.Minute
)

// A read of a block whose trace failed, inside its pause: the node was not asked.
var ErrTraceBackedOff = errors.New("its trace is not asked again yet")

// A prefetch's miss: the step reads the block itself.
var errTraceLeftToTheStep = errors.New("a prefetch asks no trace until the scanner's failed trace answers again")

type traceFailure struct {
	hash   common.Hash
	answer string
}

type traceBackoff struct {
	mu sync.Mutex
	// The last block whose trace failed in a read of the scanner's own, and the one the runtime backed off.
	failed, held traceFailure
	failures     int
	until        time.Time
	// Until a whole block's trace answers the step, at first or after one failed: the blocks ahead may hold the same
	// transaction.
	unanswered bool
	// The block read one transaction at a time.
	alone *aloneRead
}

func (b *traceBackoff) unsettled() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.unanswered
}

// The step's reading of the block one transaction at a time; another block's is dropped. It begins after the block's
// second failed trace, once enough blocks lie above it that a pool's nodes hold the same one: a transaction is asked
// by its hash alone. Not later, for a full node keeps the state of some 128 blocks.
func (s *RPCSource) aloneFor(
	ctx context.Context, position uint64, block blockRead, receipts []*types.Receipt,
) *aloneRead {
	mode := s.currentTraceMode()
	if mode.method() == "" {
		mode = traceModeCallTracer
	}
	b := &s.traceBackoff
	b.mu.Lock()
	if b.alone != nil && (b.alone.hash != block.hash || b.alone.mode != mode) {
		b.alone = nil
	}
	alone, due := b.alone, b.held.hash == block.hash && b.failures > 1
	b.mu.Unlock()
	if alone != nil || !due || !s.confirmedOnNode(ctx, position+1, traceAloneDepth) {
		return alone
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.alone, b.until = newAloneRead(block.hash, mode, receipts), time.Time{}
	return b.alone
}

func (b *traceBackoff) heldFor(hash common.Hash, now time.Time) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.held.hash != hash || !now.Before(b.until) {
		return nil
	}
	return &scan.ReadFailure{Reason: NodeTraceFailed, Err: fmt.Errorf("%w: it failed %d time(s), last: %s; asked "+
		"again from %s", ErrTraceBackedOff, b.failures, b.held.answer, b.until.UTC().Format(time.RFC3339))}
}

// Any other answer for the block ends its pause: a node that traces it, or one that now fails it otherwise.
func (b *traceBackoff) note(hash common.Hash, err error, alone bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var failure *scan.ReadFailure
	if errors.As(err, &failure) && failure.Reason == NodeTraceFailed {
		answer := err.Error()
		if len(answer) > 300 {
			answer = strings.ToValidUTF8(answer[:300], "") + "..."
		}
		b.failed, b.unanswered = traceFailure{hash: hash, answer: answer}, true
		return
	}
	if err == nil {
		b.unanswered = alone
	}
	if b.failed.hash == hash {
		b.failed = traceFailure{}
	}
	if b.held.hash == hash {
		b.held, b.failures = traceFailure{}, 0
	}
}

// BackOffTrace counts a try of the block whose trace last failed and returns when it is asked again; zero: next cycle.
func (s *RPCSource) BackOffTrace() time.Time {
	b := &s.traceBackoff
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.failed.hash == (common.Hash{}) {
		return time.Time{}
	}
	if b.held.hash != b.failed.hash {
		b.failures = 0
	}
	b.held = b.failed
	b.until = time.Time{}
	if b.alone != nil && b.alone.progressed {
		b.alone.progressed, b.failures = false, 0
	}
	b.failures++
	if b.failures < 2 {
		return b.until
	}
	pause := TraceRetryFirst
	for try := 2; try < b.failures && pause < TraceRetryCeiling; try++ {
		pause *= 2
	}
	b.until = s.clock().Add(min(pause, TraceRetryCeiling))
	return b.until
}
