package evm

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"

	"github.com/ethereum/go-ethereum/common"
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
	// From the step's failed trace to its next answer: the blocks after it may hold the same transaction.
	unanswered bool
}

func (b *traceBackoff) unsettled() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.unanswered
}

// As after the step's own failed trace: until its next trace answers.
func (b *traceBackoff) leaveToTheStep() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.unanswered = true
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
func (b *traceBackoff) note(hash common.Hash, err error) {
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
		b.unanswered = false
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
	b.failures++
	b.until = time.Time{}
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
