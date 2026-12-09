package evm

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/pkg/httpclient"

	"github.com/ethereum/go-ethereum/common"
)

// R26-SCALE-TRACE-OPERATOR: once the runtime counts a block's trace failing twice in a row, the node is not asked for
// it again until a pause ends; the pause doubles to its ceiling, and an answer or the door's pass ends it.
func TestAFailedTraceIsAskedAgainOnlyAfterItsPause(t *testing.T) {
	fixture := newRPCSourceFixture(t)
	rpc := rawFixtureRPC(t, fixture)
	rpc.errs["debug_traceBlockByNumber 0x32"] = &fakeRPCError{code: -32000, message: "execution timeout"}
	now := time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC)
	config := withChain(RPCSourceConfig{}, fixture.chainID, "debug_traceBlockByNumber")
	config.Clock = func() time.Time { return now }
	source := configuredSource(t, rpc, config)
	read := func() error {
		_, err := source.Block(context.Background(), 50)
		return err
	}
	traces := func() int { return rpc.count("debug_traceBlockByNumber") }

	// The source alone never holds a block: only the runtime, which names the run, counts a try.
	for try := 1; try <= 2; try++ {
		err := read()
		requireReadFailure(t, err, NodeTraceFailed)
		if errors.Is(err, ErrTraceBackedOff) || traces() != try {
			t.Fatalf("read %d: %v, %d traces; want the node asked each time before any pause", try, err, traces())
		}
	}
	// A first failure, which a provider's passing refusal can be, is asked again at the next cycle.
	if until := source.BackOffTrace(); !until.IsZero() {
		t.Fatalf("a first failure paused until %s", until)
	}
	if err := read(); errors.Is(err, ErrTraceBackedOff) || traces() != 3 {
		t.Fatalf("after a first failure: %v, %d traces; want the node asked again", err, traces())
	}
	asked := traces()
	for _, pause := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute,
		15 * time.Minute, 15 * time.Minute} {
		until := source.BackOffTrace()
		if !until.Equal(now.Add(pause)) {
			t.Fatalf("paused until %s, want %s after %s", until, pause, now)
		}
		now = until.Add(-time.Second)
		err := read()
		requireReadFailure(t, err, NodeTraceFailed)
		if !errors.Is(err, ErrTraceBackedOff) || traces() != asked ||
			!strings.Contains(err.Error(), "asked again from "+until.Format(time.RFC3339)) ||
			!strings.Contains(err.Error(), "execution timeout") {
			t.Fatalf("inside the pause: %v, %d traces (were %d); want the node unasked and its last answer named",
				err, traces(), asked)
		}
		now = until
		if err := read(); errors.Is(err, ErrTraceBackedOff) || traces() != asked+1 {
			t.Fatalf("at the pause's end: %v, %d traces; want the node asked again", err, traces())
		}
		asked = traces()
	}

	// A pass, as the door leaves it, is read inside the pause, and the node is not asked.
	source.BackOffTrace()
	source.PassUntraceable(&UntraceablePass{BlockHash: fixture.block.Hash().Hex(), TraceMethod: "debug_traceBlockByNumber",
		Transactions: []PassedTransaction{{Hash: fixture.tx.Hash().Hex()}}})
	if err := read(); err != nil || traces() != asked {
		t.Fatalf("the passed block: %v, %d traces (were %d)", err, traces(), asked)
	}
	source.PassUntraceable(nil)

	// A node that answers ends the pause at its next try, and nothing is held after it.
	callTracer, _, want := syntheticTraces(fixture)
	delete(rpc.errs, "debug_traceBlockByNumber 0x32")
	rpc.set(t, "debug_traceBlockByNumber 0x32", callTracer)
	now = now.Add(TraceRetryCeiling)
	for try := 1; try <= 2; try++ {
		envelope, err := source.Block(context.Background(), 50)
		if err != nil || !reflect.DeepEqual(envelope.Observations[0].InternalTransfers, want) || traces() != asked+try {
			t.Fatalf("read %d once the node answers: %v, %d traces; want the block read with its trace", try, err,
				traces())
		}
	}
	if until := source.BackOffTrace(); !until.IsZero() {
		t.Fatalf("after an answer the source still names a failed trace to pause, until %s", until)
	}
	// The answer ended the count: the block failing again is asked at the next cycle, then waits the first pause.
	rpc.errs["debug_traceBlockByNumber 0x32"] = &fakeRPCError{code: -32000, message: "execution timeout"}
	requireReadFailure(t, read(), NodeTraceFailed)
	if until := source.BackOffTrace(); !until.IsZero() {
		t.Fatalf("a first failure after an answer pauses until %s", until)
	}
	requireReadFailure(t, read(), NodeTraceFailed)
	if until := source.BackOffTrace(); !until.Equal(now.Add(TraceRetryFirst)) {
		t.Fatalf("a second failure after an answer pauses until %s, want the first pause from %s", until, now)
	}
}

// R27-SCALE-PREFETCH: from the step's failed trace until a trace of the step's answers, a prefetch asks none. The blocks
// after an untraceable one may hold the same transaction, and asked ahead at once they take the node down at once.
func TestAPrefetchAsksNoTraceWhileTheStepsFailedTraceIsUnanswered(t *testing.T) {
	fixture := newRPCSourceFixture(t)
	rpc := rawFixtureRPC(t, fixture)
	rpc.errs["debug_traceBlockByNumber 0x32"] = &fakeRPCError{code: -32000, message: "execution timeout"}
	source := configuredSource(t, rpc, withChain(RPCSourceConfig{}, fixture.chainID, "debug_traceBlockByNumber"))
	step, prefetch := context.Background(), httpclient.WithBackgroundPriority(context.Background())
	traces := func() int { return rpc.count("debug_traceBlockByNumber") }
	read := func(ctx context.Context) error {
		_, err := source.Block(ctx, 50)
		return err
	}

	for try := 1; try <= 2; try++ {
		if err := read(prefetch); errors.Is(err, errTraceLeftToTheStep) || traces() != try {
			t.Fatalf("prefetch %d before the step failed: %v, %d traces; want the trace asked", try, err, traces())
		}
	}
	requireReadFailure(t, read(step), NodeTraceFailed)
	if err := read(prefetch); !errors.Is(err, errTraceLeftToTheStep) || traces() != 3 {
		t.Fatalf("a prefetch after the step's failed trace: %v, %d traces; want a miss, the node unasked", err, traces())
	}
	// The door's pass reads the block untraced: no trace answered, so prefetches still leave it to the step.
	source.PassUntraceable(&UntraceablePass{BlockHash: fixture.block.Hash().Hex(), TraceMethod: "debug_traceBlockByNumber",
		Transactions: []PassedTransaction{{Hash: fixture.tx.Hash().Hex()}}})
	if err := read(step); err != nil || traces() != 3 {
		t.Fatalf("the passed block: %v, %d traces", err, traces())
	}
	source.PassUntraceable(nil)
	if err := read(prefetch); !errors.Is(err, errTraceLeftToTheStep) || traces() != 3 {
		t.Fatalf("a prefetch after the pass: %v, %d traces; want a miss", err, traces())
	}

	callTracer, _, _ := syntheticTraces(fixture)
	delete(rpc.errs, "debug_traceBlockByNumber 0x32")
	rpc.set(t, "debug_traceBlockByNumber 0x32", callTracer)
	if err := read(step); err != nil || traces() != 4 {
		t.Fatalf("the step once the node answers: %v, %d traces", err, traces())
	}
	if err := read(prefetch); err != nil || traces() != 5 {
		t.Fatalf("a prefetch after the step's answer: %v, %d traces; want it traced ahead again", err, traces())
	}
}

// The pause is the block's: another block at the position, after a reorg, is asked at once and starts its own count,
// and a prefetch's failure names nothing to pause.
func TestAPauseHoldsOnlyTheBlockWhoseTraceFailed(t *testing.T) {
	fixture := newRPCSourceFixture(t)
	rpc := rawFixtureRPC(t, fixture)
	rpc.errs["debug_traceBlockByNumber 0x32"] = &fakeRPCError{code: -32000, message: "execution timeout"}
	now := time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC)
	config := withChain(RPCSourceConfig{}, fixture.chainID, "debug_traceBlockByNumber")
	config.Clock = func() time.Time { return now }
	source := configuredSource(t, rpc, config)
	_, err := source.Block(httpclient.WithBackgroundPriority(context.Background()), 50)
	requireReadFailure(t, err, NodeTraceFailed)
	for try := 1; try <= 2; try++ {
		if until := source.BackOffTrace(); !until.IsZero() {
			t.Fatalf("a prefetch's failure was paused until %s; only the step's own read decides", until)
		}
	}

	failed := &scan.ReadFailure{Reason: NodeTraceFailed, Err: errors.New("execution timeout")}
	first, reorged := common.HexToHash("0xa1"), common.HexToHash("0xb2")
	source.traceBackoff.note(first, failed)
	source.BackOffTrace()
	source.traceBackoff.note(first, failed)
	if until := source.BackOffTrace(); !until.Equal(now.Add(time.Minute)) {
		t.Fatalf("a second failure in a row of one block pauses until %s, want a minute on", until)
	}
	if source.traceBackoff.heldFor(first, now) == nil || source.traceBackoff.heldFor(reorged, now) != nil {
		t.Fatal("the pause does not hold exactly the block whose trace failed")
	}
	source.traceBackoff.note(reorged, failed)
	if until := source.BackOffTrace(); !until.IsZero() || source.traceBackoff.heldFor(first, now) != nil {
		t.Fatalf("another block's first failure pauses until %s; want it asked at the next cycle, and the old block "+
			"no longer held", until)
	}
}
