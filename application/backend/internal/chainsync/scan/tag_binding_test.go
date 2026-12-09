package scan

import (
	"context"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/models"
)

// C-09: an honest load-balanced pool can answer a tag from another branch. A tag counts only where its hash is the
// canonical block of its position, both for the finality a commit writes and for the tags the checkpoint keeps, which
// every reader of a confirmed position takes; one past the blocks held binds nothing yet.
func TestATagCountsOnlyAtTheCanonicalBlockOfItsPosition(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	hash2, hash3 := testHash(2), testHash(3)
	fixture.source.setBlock(transferBlock(2, hash2, testHash(1), testHash(0x2222)))
	fixture.source.setBlock(emptyBlock(3, hash3, hash2))
	tag := func(safe, finalized *Head) {
		fixture.source.mu.Lock()
		defer fixture.source.mu.Unlock()
		fixture.source.heads = Heads{Observed: Head{Position: 3, Hash: hash3}, Safe: safe, Finalized: finalized,
			ObservedAt: fixture.source.heads.ObservedAt}
	}
	// A block's finality is its events'.
	finalityAtBlock := func(position int64) string {
		t.Helper()
		var event string
		if err := fixture.db.Raw(`SELECT COALESCE(max(finality), '-') FROM chain_events WHERE blockchain_id = ?
			AND block_position = ?`, fixture.blockchainID, position).Row().Scan(&event); err != nil {
			t.Fatal(err)
		}
		return event
	}

	// Safe at block 3, not yet held while block 2 commits; finalized at 2 with another branch's hash.
	tag(&Head{Position: 3, Hash: hash3}, &Head{Position: 2, Hash: testHash(0xb0b)})
	for step := range 2 {
		if result, err := fixture.scanner.RunOnce(context.Background()); err != nil || result.Outcome != OutcomeBlock {
			t.Fatalf("step %d: %+v %v", step, result, err)
		}
	}
	if event := finalityAtBlock(2); event != string(models.ChainFinalityProvisional) {
		t.Fatalf("block 2's events committed %s, want provisional: no tag bound it", event)
	}
	checkpoint := fixture.checkpoint(t)
	if checkpoint.SafePosition == nil || *checkpoint.SafePosition != 3 || checkpoint.FinalizedPosition != nil ||
		checkpoint.FinalizedHash != nil {
		t.Fatalf("the checkpoint keeps safe %v and finalized %v, want safe 3 and no finalized tag",
			checkpoint.SafePosition, checkpoint.FinalizedPosition)
	}

	// The same pool answers finalized at 2 from the canonical branch: the next step keeps it.
	tag(&Head{Position: 3, Hash: hash3}, &Head{Position: 2, Hash: hash2})
	if result, err := fixture.scanner.RunOnce(context.Background()); err != nil || result.Outcome != OutcomeNoWork {
		t.Fatalf("the step at the head: %+v %v", result, err)
	}
	if checkpoint := fixture.checkpoint(t); checkpoint.FinalizedPosition == nil || *checkpoint.FinalizedPosition != 2 ||
		checkpoint.FinalizedHash == nil || *checkpoint.FinalizedHash != hash2 {
		t.Fatalf("the checkpoint keeps finalized %v, want block 2's tag", checkpoint.FinalizedPosition)
	}
}
