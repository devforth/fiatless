package scan

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
)

// A decoder that panics on a node's answer did so in a read-ahead goroutine, past every recover, and killed the
// process with every chain in it (round 29, CC-50). The read ahead now fails like any other: the block is read
// again on the caller's goroutine, where the task's recover turns the same panic into the task's error.
func TestAPanicReadingAheadFailsThatReadAndNotTheProcess(t *testing.T) {
	var ahead, foreground atomic.Int64
	prefetch := newPrefetcher(func(_ context.Context, position uint64, budget int) (decodedBlock, error) {
		if budget != 0 {
			ahead.Add(1)
			panic("index out of range [256] with length 256")
		}
		foreground.Add(1)
		return decodedBlock{header: BlockHeader{Position: position}, revision: 1}, nil
	}, 3)
	if _, err := prefetch.get(context.Background(), 1, 1); err != nil {
		t.Fatal(err)
	}
	for position := uint64(2); position <= 4; position++ {
		block, err := prefetch.get(context.Background(), position, 1)
		if err != nil || block.header.Position != position {
			t.Fatalf("get(%d) after its read ahead panicked = %+v, %v; want it read again", position, block, err)
		}
	}
	if ahead.Load() == 0 || foreground.Load() != 4 {
		t.Fatalf("%d reads ahead panicked and %d ran on the caller; want some, then all 4 read again", ahead.Load(),
			foreground.Load())
	}

	// The caller's own read panics where its task recovers it.
	panicking := newPrefetcher(func(context.Context, uint64, int) (decodedBlock, error) {
		panic("index out of range [256] with length 256")
	}, 0)
	defer func() {
		if recovered := recover(); recovered == nil || !strings.Contains(recovered.(string), "index out of range") {
			t.Fatalf("the caller's read recovered %v, want the decoder's panic", recovered)
		}
	}()
	_, _ = panicking.get(context.Background(), 1, 1)
}
