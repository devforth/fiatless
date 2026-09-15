package scan

import (
	"context"
	"errors"
	"testing"
	"time"
)

// A drain's time budget ends mid-step on most drains while the scanner is
// behind: the node's limiter queues the head read behind the prefetch, and the
// step's context runs out while it waits. The step made no claim about the
// chain, so it gives the lease back and marks nothing. On Sepolia
// (2026-09-15) every such step set scanner_stale and a last_error, the task
// was recorded as failed, and the lane read as unhealthy while it was in fact
// catching up.
func TestAStepCutByItsContextReleasesTheLeaseWithoutAFailure(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	hash2 := testHash(2)
	fixture.source.setHeads(2, hash2)
	fixture.source.setBlock(emptyBlock(2, hash2, testHash(1)))
	if _, err := fixture.scanner.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	before := fixture.checkpoint(t)
	if before.ScannerStale || before.LastError != nil || before.NextPosition != 3 {
		t.Fatalf("checkpoint after a committed block = %#v", before)
	}

	// The next head read outlives the step's budget.
	fixture.source.setHeads(3, testHash(3))
	fixture.source.headsHook = func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	_, err := fixture.scanner.RunOnce(ctx)
	if !errors.Is(err, ErrStepInterrupted) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("interrupted step error = %v", err)
	}
	after := fixture.checkpoint(t)
	if after.LeaseOwner != nil || after.LeaseAcquiredAt != nil || after.LeaseExpiresAt != nil {
		t.Fatalf("interrupted step kept the lease: %#v", after)
	}
	if after.ScannerStale || after.LastError != nil || after.NextPosition != before.NextPosition {
		t.Fatalf("interrupted step was recorded as a failure: %#v", after)
	}
}

// The same read failing on its own merits is still a failure: the step's
// context is intact, so the node, not the budget, refused.
func TestAReadThatFailsWithinBudgetIsStillAFailure(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	fixture.source.setHeads(2, testHash(2))
	fixture.source.headsHook = func(context.Context) error { return errors.New("node refused") }

	_, err := fixture.scanner.RunOnce(context.Background())
	if errors.Is(err, ErrStepInterrupted) || err == nil {
		t.Fatalf("refused head read error = %v", err)
	}
	checkpoint := fixture.checkpoint(t)
	if !checkpoint.ScannerStale || checkpoint.LastError == nil || *checkpoint.LastError != "read_heads_failed" || checkpoint.LeaseOwner != nil {
		t.Fatalf("refused head read checkpoint = %#v", checkpoint)
	}
}
