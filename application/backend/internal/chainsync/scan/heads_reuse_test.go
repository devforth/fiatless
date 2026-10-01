package scan

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func headsReuseScanner(t *testing.T, fixture scannerFixture, reuse time.Duration) (*Scanner[testObservation], *atomic.Int32) {
	t.Helper()
	var reads atomic.Int32
	fixture.source.mu.Lock()
	fixture.source.headsHook = func(context.Context) error { reads.Add(1); return nil }
	fixture.source.mu.Unlock()
	config := fixture.config
	config.HeadsReuse = reuse
	scanner, err := NewScanner(fixture.db, fixture.source, fixture.decoder, fixture.writer, config)
	if err != nil {
		t.Fatal(err)
	}
	return scanner, &reads
}

func exposeChain(fixture scannerFixture, from, to uint64) {
	for position := from; position <= to; position++ {
		fixture.source.setBlock(emptyBlock(position, testHash(int(position)), testHash(int(position)-1)))
	}
	fixture.source.setHeads(to, testHash(int(to)))
}

func stepTo(t *testing.T, scanner *Scanner[testObservation], position int64) {
	t.Helper()
	result, err := scanner.RunOnce(context.Background())
	if err != nil || result.Outcome != OutcomeBlock || result.Position == nil || *result.Position != position {
		t.Fatalf("step to %d = %+v, %v", position, result, err)
	}
}

func TestAStepBelowTheHeadReusesTheLastHeadsAndTheTipStepAsksTheNode(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	exposeChain(fixture, 2, 5)
	scanner, reads := headsReuseScanner(t, fixture, time.Second)

	for position := int64(2); position <= 4; position++ {
		stepTo(t, scanner, position)
	}
	// Once in a normal run; twice only if a loaded machine outlasts the window.
	if got := reads.Load(); got >= 3 {
		t.Fatalf("three steps below the observed head read the heads %d times", got)
	}
	before := reads.Load()
	stepTo(t, scanner, 5)
	if got := reads.Load(); got != before+1 {
		t.Fatalf("the step for the head block itself reused the heads: %d reads, want %d", got, before+1)
	}
	exposeChain(fixture, 6, 6)
	stepTo(t, scanner, 6)
	if got := reads.Load(); got != before+2 {
		t.Fatalf("a step past the reused head did not ask the node: %d reads, want %d", got, before+2)
	}
}

func TestReusedHeadsExpire(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	exposeChain(fixture, 2, 9)
	scanner, reads := headsReuseScanner(t, fixture, 50*time.Millisecond)

	stepTo(t, scanner, 2)
	time.Sleep(80 * time.Millisecond)
	stepTo(t, scanner, 3)
	if got := reads.Load(); got != 2 {
		t.Fatalf("a step after the reuse window read the heads %d times in all, want 2", got)
	}
}

func TestHeadsReuseIsBounded(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	for _, reuse := range []time.Duration{-time.Nanosecond, MaximumHeadsReuse + time.Nanosecond} {
		config := fixture.config
		config.HeadsReuse = reuse
		if _, err := NewScanner(fixture.db, fixture.source, fixture.decoder, fixture.writer, config); !errors.Is(err, ErrInvalidConfiguration) {
			t.Fatalf("heads reuse %s: err = %v", reuse, err)
		}
	}
}
