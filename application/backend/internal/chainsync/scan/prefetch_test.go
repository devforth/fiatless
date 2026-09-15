package scan

import (
	"context"
	"errors"
	"testing"
	"time"
)

// The live scanner asks for one block at a time and waits for two round trips
// to a remote node before it asks for the next. With the node's own limiter at
// 10 requests per second it used ~3.4 of them and made 1.6 blocks/s on Nile
// (2026-09-15), so an 11-hour sleep took 5 hours to recover. A prefetch keeps
// the next blocks in flight while the scanner commits the current one; it
// changes when requests are made, never what is served.

func newPrefetchFixture(t *testing.T, depth int) (*PrefetchSource[testObservation], *fakeSource) {
	t.Helper()
	inner := &fakeSource{
		blocks:      map[uint64]BlockEnvelope[testObservation]{},
		blockErrors: map[uint64]error{},
		headerCalls: map[uint64]int{},
		blockCalls:  map[uint64]int{},
	}
	for position := uint64(1); position <= 20; position++ {
		inner.setBlock(BlockEnvelope[testObservation]{
			Position: position, Hash: hashAt(position), ParentHash: hashAt(position - 1),
		})
	}
	return NewPrefetchSource[testObservation](inner, depth), inner
}

func hashAt(position uint64) string { return "0x" + string(rune('a'+position%26)) }

// waitForCalls polls until every listed position has been requested at least
// once, or fails. The prefetch runs in the background; the assertion is about
// what was requested, not when it finished.
func waitForCalls(t *testing.T, inner *fakeSource, positions ...uint64) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		inner.mu.RLock()
		missing := false
		for _, position := range positions {
			if inner.blockCalls[position] == 0 {
				missing = true
			}
		}
		inner.mu.RUnlock()
		if !missing {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	inner.mu.RLock()
	defer inner.mu.RUnlock()
	t.Fatalf("prefetch never requested every one of %v; calls = %v", positions, inner.blockCalls)
}

func calls(inner *fakeSource, position uint64) int {
	inner.mu.RLock()
	defer inner.mu.RUnlock()
	return inner.blockCalls[position]
}

func TestAServedBlockPutsTheNextOnesInFlight(t *testing.T) {
	source, inner := newPrefetchFixture(t, 3)
	if _, err := source.Block(context.Background(), 5); err != nil {
		t.Fatal(err)
	}
	// 6, 7 and 8 are requested without the scanner asking for them.
	waitForCalls(t, inner, 6, 7, 8)
	if got := calls(inner, 9); got != 0 {
		t.Fatalf("position 9 was requested %d times beyond the depth of 3", got)
	}
	// And serving them costs no second request.
	for position := uint64(6); position <= 8; position++ {
		block, err := source.Block(context.Background(), position)
		if err != nil || block.Position != position {
			t.Fatalf("Block(%d) = %+v, %v", position, block, err)
		}
		if got := calls(inner, position); got != 1 {
			t.Fatalf("position %d was requested %d times, want the one prefetch", position, got)
		}
	}
}

func TestARequestBehindTheCursorDropsWhatWasPrefetched(t *testing.T) {
	source, inner := newPrefetchFixture(t, 3)
	if _, err := source.Block(context.Background(), 5); err != nil {
		t.Fatal(err)
	}
	waitForCalls(t, inner, 6, 7, 8)
	// A rewind: the chain reorganised and block 6 is now a different block.
	// The scanner asks for an earlier position first, which is the only way
	// the source can tell.
	inner.setBlock(BlockEnvelope[testObservation]{Position: 6, Hash: "0xreorged", ParentHash: hashAt(5)})
	if _, err := source.Block(context.Background(), 4); err != nil {
		t.Fatal(err)
	}
	block, err := source.Block(context.Background(), 6)
	if err != nil {
		t.Fatal(err)
	}
	if block.Hash != "0xreorged" {
		t.Fatalf("Block(6) after a rewind served the prefetched %q, want the node's current %q", block.Hash, "0xreorged")
	}
}

func TestAFailedPrefetchIsNeverServed(t *testing.T) {
	source, inner := newPrefetchFixture(t, 2)
	boom := errors.New("node hiccup")
	inner.setBlockError(7, boom)
	if _, err := source.Block(context.Background(), 5); err != nil {
		t.Fatal(err)
	}
	waitForCalls(t, inner, 6, 7)
	if _, err := source.Block(context.Background(), 6); err != nil {
		t.Fatal(err)
	}
	// The node recovers between the prefetch and the request. The failed
	// prefetch must not decide the outcome: the request fetches afresh.
	inner.setBlock(BlockEnvelope[testObservation]{Position: 7, Hash: hashAt(7), ParentHash: hashAt(6)})
	block, err := source.Block(context.Background(), 7)
	if err != nil || block.Position != 7 {
		t.Fatalf("Block(7) after the node recovered = %+v, %v; a failed prefetch was served", block, err)
	}
	if got := calls(inner, 7); got != 2 {
		t.Fatalf("position 7 was requested %d times, want the failed prefetch and one fresh fetch", got)
	}
}

func TestNothingPastTheObservedHeadIsRequested(t *testing.T) {
	source, inner := newPrefetchFixture(t, 4)
	inner.setHeads(6, hashAt(6))
	if _, err := source.Heads(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := source.Block(context.Background(), 5); err != nil {
		t.Fatal(err)
	}
	waitForCalls(t, inner, 6)
	time.Sleep(20 * time.Millisecond)
	for position := uint64(7); position <= 9; position++ {
		if got := calls(inner, position); got != 0 {
			t.Fatalf("position %d past the observed head 6 was requested", position)
		}
	}
}

func TestADepthOfZeroIsAPlainDelegate(t *testing.T) {
	source, inner := newPrefetchFixture(t, 0)
	if _, err := source.Block(context.Background(), 5); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	for position := uint64(6); position <= 8; position++ {
		if got := calls(inner, position); got != 0 {
			t.Fatalf("depth 0 requested position %d", position)
		}
	}
}

// The prefetch shares the node's limiter with the scanner's own reads. It
// marks its requests as background so the transport admits them one token at
// a time and the scanner's head read is never queued behind the whole
// look-ahead.
func TestPrefetchedBlocksAreRequestedAsBackgroundWork(t *testing.T) {
	source, inner := newPrefetchFixture(t, 3)
	if _, err := source.Block(context.Background(), 5); err != nil {
		t.Fatal(err)
	}
	waitForCalls(t, inner, 6, 7, 8)
	if inner.wasBackground(5) {
		t.Fatal("the scanner's own request was marked as background work")
	}
	for position := uint64(6); position <= 8; position++ {
		if !inner.wasBackground(position) {
			t.Fatalf("the prefetch of %d was not marked as background work", position)
		}
	}
}
