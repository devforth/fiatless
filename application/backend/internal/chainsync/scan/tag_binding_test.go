package scan

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// An honest load-balanced pool can answer a tag from another branch. A tag counts only where its hash is the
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
	// The finalized tag stays at block 1, where provisioning bound it.
	checkpoint := fixture.checkpoint(t)
	if checkpoint.SafePosition == nil || *checkpoint.SafePosition != 3 || checkpoint.FinalizedPosition == nil ||
		*checkpoint.FinalizedPosition != 1 || checkpoint.FinalizedHash == nil || *checkpoint.FinalizedHash != testHash(1) {
		t.Fatalf("the checkpoint keeps safe %v and finalized %v, want safe 3 and finalized still at block 1",
			checkpoint.SafePosition, checkpoint.FinalizedPosition)
	}

	// The same pool answers finalized at 2 from the canonical branch: the next step keeps it.
	tag(&Head{Position: 3, Hash: hash3}, &Head{Position: 2, Hash: hash2})
	testutil.MustExec(t, fixture.db, `UPDATE chain_sync_checkpoints
		SET last_successful_scan_at = last_successful_scan_at - interval '1 hour' WHERE blockchain_id = ?`, fixture.blockchainID)
	if result, err := fixture.scanner.RunOnce(context.Background()); err != nil || result.Outcome != OutcomeNoWork {
		t.Fatalf("the step at the head: %+v %v", result, err)
	}
	checkpoint = fixture.checkpoint(t)
	if checkpoint.FinalizedPosition == nil || *checkpoint.FinalizedPosition != 2 ||
		checkpoint.FinalizedHash == nil || *checkpoint.FinalizedHash != hash2 {
		t.Fatalf("the checkpoint keeps finalized %v, want block 2's tag", checkpoint.FinalizedPosition)
	}
	// A step with no new block is a successful scan too: the watchdog's age follows the steps, not the chain's blocks.
	if at := checkpoint.LastSuccessfulScanAt; at == nil || time.Since(*at) > 30*time.Minute {
		t.Fatalf("the step at the head left last_successful_scan_at at %v", at)
	}
}

// The checkpoint after block last of the chain retention_test.go seeds, with the finalized tag an in-order read bound.
func storeFinalized(t *testing.T, fixture scannerFixture, last, finalized int) {
	t.Helper()
	seedChain(t, fixture.db, fixture.blockchainID, 2, int64(last))
	advanceCheckpoint(t, fixture.db, fixture.blockchainID, int64(last))
	testutil.MustExec(t, fixture.db, `UPDATE chain_sync_checkpoints SET finalized_position = ?, finalized_hash = ?
		WHERE blockchain_id = ?`, finalized, testHash(finalized), fixture.blockchainID)
}

// One step on heads, the source serving blocks as well.
func stepOn(
	t *testing.T, fixture scannerFixture, want Outcome, heads Heads, blocks ...BlockEnvelope[testObservation],
) Result {
	t.Helper()
	for _, block := range blocks {
		fixture.source.setBlock(block)
	}
	heads.ObservedAt = time.Now().UTC()
	fixture.source.mu.Lock()
	fixture.source.heads = heads
	fixture.source.mu.Unlock()
	result, err := fixture.scanner.RunOnce(context.Background())
	if err != nil || result.Outcome != want {
		t.Fatalf("step to %d: %+v, %v; want %s", heads.Observed.Position, result, err, want)
	}
	return result
}

// The stored finalized and safe positions, -1 for none.
func storedTags(t *testing.T, fixture scannerFixture) (finalized, safe int64) {
	t.Helper()
	checkpoint := fixture.checkpoint(t)
	finalized, safe = -1, -1
	if checkpoint.FinalizedPosition != nil {
		finalized = *checkpoint.FinalizedPosition
	}
	if checkpoint.SafePosition != nil {
		safe = *checkpoint.SafePosition
	}
	return finalized, safe
}

func tagAt(n int) *Head { return &Head{Position: uint64(n), Hash: testHash(n)} }

func blockAt(n int) BlockEnvelope[testObservation] {
	return emptyBlock(uint64(n), testHash(n), testHash(n-1))
}

// Block n of a branch that leaves the stored chain after block from.
func forkAt(from, n int) BlockEnvelope[testObservation] {
	parent := testHash(0x10000 + n - 1)
	if n == from+1 {
		parent = testHash(from)
	}
	return emptyBlock(uint64(n), testHash(0x10000+n), parent)
}

// Where finality trails the head by more than the window (OP-stack and Arbitrum networks under defaults), a read that
// leaves the finalized tag out, or names a block a prune deleted, keeps the stored tag: the prune keeps every block
// from it up, the next in-order tag binds, and a rewind above it is followed and keeps it.
func TestAReadThatBindsNoFinalizedTagKeepsTheStoredOne(t *testing.T) {
	t.Parallel()
	fixture := newScannerFixture(t, 4, nil) // a window of 256 blocks
	storeFinalized(t, fixture, 700, 300)
	expect := func(step string, finalized, safe int64) {
		t.Helper()
		if gotFinalized, gotSafe := storedTags(t, fixture); gotFinalized != finalized || gotSafe != safe {
			t.Fatalf("%s: the checkpoint keeps finalized %d and safe %d, want %d and %d", step, gotFinalized, gotSafe,
				finalized, safe)
		}
	}

	// No finalized tag, and a lagging backend's safe tag below the stored finalized one, which gives way to it.
	stepOn(t, fixture, OutcomeBlock, Heads{Observed: *tagAt(701), Safe: tagAt(295)}, blockAt(701))
	expect("a read without the finalized tag", 300, -1)
	pruned, err := smallBatches(fixture).Prune(context.Background())
	if err != nil || pruned.Floor != 300 || pruned.Deleted != 298 {
		t.Fatalf("prune = %+v, %v; want the blocks below the finalized tag at 300 deleted and the rest kept", pruned, err)
	}
	stepOn(t, fixture, OutcomeBlock, Heads{Observed: *tagAt(702), Finalized: tagAt(290)}, blockAt(702))
	expect("a read naming a finalized block the prune deleted", 300, -1)
	stepOn(t, fixture, OutcomeBlock, Heads{Observed: *tagAt(703), Finalized: tagAt(303)}, blockAt(703))
	expect("the next in-order read", 303, -1)

	tip := Head{Position: 705, Hash: forkAt(701, 705).Hash}
	result := stepOn(t, fixture, OutcomeRewound, Heads{Observed: tip},
		forkAt(701, 702), forkAt(701, 703), forkAt(701, 704), forkAt(701, 705))
	if result.NextPosition != 702 {
		t.Fatalf("the rewind left next position %d, want 702", result.NextPosition)
	}
	expect("a rewind to block 701", 303, -1)
	for range 4 {
		stepOn(t, fixture, OutcomeBlock, Heads{Observed: tip})
	}
	if checkpoint := fixture.checkpoint(t); checkpoint.LastBlockHash == nil || *checkpoint.LastBlockHash != tip.Hash {
		t.Fatalf("the scanner did not follow the branch to %s", tip.Hash)
	}
	expect("the branch followed", 303, -1)
}

// A halt stores the tags a step would: a halting read that binds no finalized tag keeps the stored one through the
// operator's clear-halt and the prune after it, so finality that trails the head past the window still binds.
func TestAHaltKeepsTheStoredFinalizedTagThroughAClearHalt(t *testing.T) {
	t.Parallel()
	fixture := newScannerFixture(t, 4, nil) // a window of 256 blocks
	storeFinalized(t, fixture, 700, 300)
	// The node serves block 702 for position 701, on a read with no finalized tag and another branch's safe tag.
	fixture.source.mu.Lock()
	fixture.source.blocks[701] = blockAt(702)
	fixture.source.heads = Heads{Observed: *tagAt(705), Safe: &Head{Position: 600, Hash: testHash(0xb0b)},
		ObservedAt: time.Now().UTC()}
	fixture.source.mu.Unlock()
	if _, err := fixture.scanner.RunOnce(context.Background()); !errors.Is(err, ErrHalted) {
		t.Fatalf("a block at the wrong position = %v, want the halt", err)
	}
	if finalized, safe := storedTags(t, fixture); finalized != 300 || safe != -1 {
		t.Fatalf("the halt stored finalized %d and safe %d, want the stored 300 and no unbound safe tag", finalized, safe)
	}
	// The clear-halt door's own UPDATE.
	testutil.MustExec(t, fixture.db, `UPDATE chain_sync_checkpoints SET halted_at = NULL, halt_reason = NULL,
		last_error = NULL, updated_at = clock_timestamp() WHERE blockchain_id = ? AND halted_at IS NOT NULL`,
		fixture.blockchainID)
	pruned, err := smallBatches(fixture).Prune(context.Background())
	if err != nil || pruned.Floor != 300 {
		t.Fatalf("prune = %+v, %v; want the floor at the kept finalized tag 300", pruned, err)
	}
	stepOn(t, fixture, OutcomeBlock, Heads{Observed: *tagAt(701), Finalized: tagAt(301)}, blockAt(701))
	if finalized, _ := storedTags(t, fixture); finalized != 301 {
		t.Fatalf("finalized %d after the clear, want the next in-order tag 301", finalized)
	}
}

// A halt with the scanner behind the finalized tag keeps none, as a step does.
func TestAHaltBehindTheFinalizedTagKeepsNoStoredOne(t *testing.T) {
	t.Parallel()
	fixture := newScannerFixture(t, 4, nil)
	storeFinalized(t, fixture, 10, 8)
	fixture.source.mu.Lock()
	fixture.source.blocks[11] = blockAt(12)
	fixture.source.heads = Heads{Observed: *tagAt(2000), Finalized: tagAt(1600), ObservedAt: time.Now().UTC()}
	fixture.source.mu.Unlock()
	if _, err := fixture.scanner.RunOnce(context.Background()); !errors.Is(err, ErrHalted) {
		t.Fatalf("a block at the wrong position = %v, want the halt", err)
	}
	if finalized, _ := storedTags(t, fixture); finalized != -1 {
		t.Fatalf("a halt at block 11 under a finalized tag at 1600 kept finalized %d, want none", finalized)
	}
}

// A halt on a node head below the stored finalized tag drops the tag rather than the halt.
func TestAHaltBelowTheStoredFinalizedTagStillLands(t *testing.T) {
	t.Parallel()
	fixture := newScannerFixture(t, 4, nil)
	storeFinalized(t, fixture, 700, 300)
	fixture.source.setHeads(3, testHash(0xdead))
	if _, err := fixture.scanner.RunOnce(context.Background()); !errors.Is(err, ErrHalted) {
		t.Fatalf("a node reset below the checkpoint = %v, want the halt", err)
	}
	checkpoint := fixture.checkpoint(t)
	if checkpoint.HaltReason == nil || *checkpoint.HaltReason != NodeHeadBelowCheckpoint ||
		checkpoint.ObservedPosition == nil || *checkpoint.ObservedPosition != 3 || checkpoint.FinalizedPosition != nil {
		t.Fatalf("halted %v at observed %v with finalized %v, want %s at 3 with none", checkpoint.HaltReason,
			checkpoint.ObservedPosition, checkpoint.FinalizedPosition, NodeHeadBelowCheckpoint)
	}
}

// A kept tag only ever names a canonical block: a rewind that orphans the stored finalized block drops it.
func TestARewindThatOrphansTheStoredFinalizedBlockDropsTheTag(t *testing.T) {
	t.Parallel()
	fixture := newScannerFixture(t, 4, nil)
	storeFinalized(t, fixture, 10, 8)
	tip := Head{Position: 11, Hash: forkAt(7, 11).Hash}
	result := stepOn(t, fixture, OutcomeRewound, Heads{Observed: tip},
		blockAt(7), forkAt(7, 8), forkAt(7, 9), forkAt(7, 10), forkAt(7, 11))
	if finalized, _ := storedTags(t, fixture); result.NextPosition != 8 || finalized != -1 {
		t.Fatalf("the rewind to block 7 left next position %d and finalized %d, want 8 and none", result.NextPosition,
			finalized)
	}
}

// A scanner behind the finalized tag keeps none, as before the tag binds: the prune holds only the window while it
// catches up.
func TestAScannerBehindTheFinalizedTagKeepsNoStoredOne(t *testing.T) {
	t.Parallel()
	fixture := newScannerFixture(t, 4, nil)
	storeFinalized(t, fixture, 10, 8)
	stepOn(t, fixture, OutcomeBlock, Heads{Observed: *tagAt(2000), Finalized: tagAt(1600)}, blockAt(11))
	if finalized, _ := storedTags(t, fixture); finalized != -1 {
		t.Fatalf("a scanner at block 11 under a finalized tag at 1600 kept finalized %d, want none", finalized)
	}
}
