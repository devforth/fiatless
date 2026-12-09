package scan

import (
	"context"
	"errors"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/models"
)

// Provisioning keeps a checkpoint the node disagrees with; the scanner's own step resolves it.

func provisionSeeingBoundary(t *testing.T, scanner *Scanner[testObservation]) ProvisionBoundary {
	t.Helper()
	var seen []ProvisionBoundary
	if _, err := ProvisionAllWithPreflight(t.Context(),
		func(_ context.Context, boundaries []ProvisionBoundary) error {
			seen = append(seen, boundaries...)
			return nil
		}, scanner); err != nil {
		t.Fatalf("provision after the restart: %v", err)
	}
	if len(seen) != 1 {
		t.Fatalf("preflight saw %d boundaries, want 1", len(seen))
	}
	return seen[0]
}

func requireStep(t *testing.T, scanner *Scanner[testObservation], outcome Outcome, position int64) Result {
	t.Helper()
	step, err := scanner.RunOnce(t.Context())
	if err != nil || step.Outcome != outcome || step.Position == nil || *step.Position != position {
		t.Fatalf("step = %+v, %v; want %s at %d", step, err, outcome, position)
	}
	return step
}

func TestARestartKeepsACheckpointWhoseAnchorWasReorgedAndTheScannerRewindsIt(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	hash1, old2 := testHash(1), testHash(60)
	fixture.source.setBlock(emptyBlock(2, old2, hash1))
	fixture.source.setHeads(2, old2)
	requireStep(t, fixture.scanner, OutcomeBlock, 2)

	// While the process is down, the anchored tip is replaced by a block of the same height.
	new2, new3 := testHash(61), testHash(62)
	fixture.source.setBlock(emptyBlock(2, new2, hash1))
	fixture.source.setBlock(emptyBlock(3, new3, new2))
	fixture.source.setHeads(3, new3)

	restarted := fixture.replacementScanner(t, "restarted", fixture.writer)
	// The preflight checks the branch the node serves, not the orphaned block.
	if boundary := provisionSeeingBoundary(t, restarted); boundary.Position != 2 || boundary.BlockHash != new2 {
		t.Fatalf("preflight boundary = %+v, want the node's block 2 %s", boundary, new2)
	}
	rewound := requireStep(t, restarted, OutcomeRewound, 1)
	if rewound.ReorgDepth != 1 || rewound.NextPosition != 2 {
		t.Fatalf("rewind = %+v, want the running scanner's one-block rewind", rewound)
	}
	requireStep(t, restarted, OutcomeBlock, 2)
	requireStep(t, restarted, OutcomeBlock, 3)
	checkpoint := fixture.checkpoint(t)
	if checkpoint.HaltedAt != nil || checkpoint.ScannerStale || *checkpoint.LastBlockHash != new3 {
		t.Fatalf("checkpoint after the restart = %+v, want it on the new branch", checkpoint)
	}
	var orphaned int64
	if err := fixture.db.Model(&models.ChainBlock{}).Where("blockchain_id = ? AND block_hash = ? AND status = ?",
		fixture.blockchainID, old2, models.ChainBlockStatusOrphaned).Count(&orphaned).Error; err != nil || orphaned != 1 {
		t.Fatalf("orphaned old block 2 = %d, %v", orphaned, err)
	}
}

// Beyond the reorg depth the restarted scanner halts as a running one does; provisioning does not refuse.
func TestARestartLeavesAForkBeyondTheReorgDepthToTheScannersHalt(t *testing.T) {
	fixture := newScannerFixture(t, 1, nil)
	hash1, old2, old3 := testHash(1), testHash(70), testHash(71)
	fixture.source.setBlock(emptyBlock(2, old2, hash1))
	fixture.source.setBlock(emptyBlock(3, old3, old2))
	fixture.source.setHeads(3, old3)
	requireStep(t, fixture.scanner, OutcomeBlock, 2)
	requireStep(t, fixture.scanner, OutcomeBlock, 3)

	new2, new3, new4 := testHash(72), testHash(73), testHash(74)
	fixture.source.setBlock(emptyBlock(2, new2, hash1))
	fixture.source.setBlock(emptyBlock(3, new3, new2))
	fixture.source.setBlock(emptyBlock(4, new4, new3))
	fixture.source.setHeads(4, new4)

	restarted := fixture.replacementScanner(t, "restarted", fixture.writer)
	if _, err := restarted.Provision(t.Context()); err != nil {
		t.Fatalf("provision after the restart: %v", err)
	}
	if _, err := restarted.RunOnce(t.Context()); !errors.Is(err, ErrHalted) {
		t.Fatalf("first step after the restart = %v, want the scanner's halt", err)
	}
	checkpoint := fixture.checkpoint(t)
	if checkpoint.HaltReason == nil || *checkpoint.HaltReason != "reorg_depth_exceeded" || checkpoint.NextPosition != 4 {
		t.Fatalf("checkpoint = %+v, want halted on reorg_depth_exceeded at 4", checkpoint)
	}
	var canonical int64
	if err := fixture.db.Model(&models.ChainBlock{}).Where("blockchain_id = ? AND position IN (2,3) AND status = 'canonical'",
		fixture.blockchainID).Count(&canonical).Error; err != nil || canonical != 2 {
		t.Fatalf("canonical blocks 2 and 3 after the halt = %d, %v; want both untouched", canonical, err)
	}
}

// A restart keeps a halted checkpoint as a running process does, so clearing the halt resumes it with no second restart.
func TestARestartKeepsAHaltedCheckpointForClearHalt(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	hash1, hash2 := testHash(1), testHash(96)
	fixture.source.setBlock(emptyBlock(2, hash2, hash1))
	fixture.source.setHeads(2, hash2)
	if err := fixture.db.Exec(`UPDATE chain_sync_checkpoints
		   SET halted_at = clock_timestamp(), halt_reason = 'operator_halt', scanner_stale = true, scanner_lag = NULL
		 WHERE blockchain_id = ?`, fixture.blockchainID).Error; err != nil {
		t.Fatal(err)
	}

	restarted := fixture.replacementScanner(t, "restarted", fixture.writer)
	if boundary := provisionSeeingBoundary(t, restarted); boundary.Position != 1 || boundary.BlockHash != hash1 {
		t.Fatalf("preflight boundary = %+v, want the stored anchor", boundary)
	}
	if _, err := restarted.RunOnce(t.Context()); !errors.Is(err, ErrHalted) {
		t.Fatalf("step on a halted checkpoint = %v, want the halt", err)
	}
	if checkpoint := fixture.checkpoint(t); checkpoint.HaltedAt == nil || checkpoint.NextPosition != 2 {
		t.Fatalf("checkpoint = %+v, want it halted where it stood", checkpoint)
	}

	if err := fixture.db.Exec(`UPDATE chain_sync_checkpoints SET halted_at = NULL, halt_reason = NULL, last_error = NULL
		 WHERE blockchain_id = ?`, fixture.blockchainID).Error; err != nil {
		t.Fatal(err)
	}
	requireStep(t, restarted, OutcomeBlock, 2)
}

// Solana commits an empty slot as a step of its own, so the checkpoint can rest past its last block.
func TestARestartKeepsACheckpointRestingPastAnEmptyPosition(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	hash1, hash3 := testHash(1), testHash(80)
	fixture.source.setBlockError(2, ErrNoBlockAtPosition)
	fixture.source.setBlock(emptyBlock(3, hash3, hash1))
	fixture.source.setHeads(3, hash3)
	skipped, err := fixture.scanner.RunOnce(t.Context())
	if err != nil || skipped.Outcome != OutcomeSkipped || skipped.NextPosition != 3 {
		t.Fatalf("skip = %+v, %v", skipped, err)
	}

	restarted := fixture.replacementScanner(t, "restarted", fixture.writer)
	if boundary := provisionSeeingBoundary(t, restarted); boundary.Position != 1 || boundary.BlockHash != hash1 {
		t.Fatalf("preflight boundary = %+v, want the last real block 1", boundary)
	}
	requireStep(t, restarted, OutcomeBlock, 3)
}

// A reorg fence clears scanner_lag; a process stopped before the rewind must still come back.
func TestARestartKeepsACheckpointWhoseReorgFenceIsUp(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	hash1, old2 := testHash(1), testHash(90)
	fixture.source.setBlock(emptyBlock(2, old2, hash1))
	fixture.source.setHeads(2, old2)
	requireStep(t, fixture.scanner, OutcomeBlock, 2)

	new2, new3 := testHash(91), testHash(92)
	fixture.source.setBlock(emptyBlock(2, new2, hash1))
	fixture.source.setBlock(emptyBlock(3, new3, new2))
	fixture.source.setHeads(3, new3)
	fixture.source.setBlockError(1, errors.New("node timeout"))
	if _, err := fixture.scanner.RunOnce(t.Context()); err == nil {
		t.Fatal("premise: the ancestor read should fail the step")
	}
	if checkpoint := fixture.checkpoint(t); checkpoint.ScannerLag != nil || !checkpoint.ScannerStale {
		t.Fatalf("premise: the reorg fence should be up: %+v", checkpoint)
	}

	fixture.source.setBlock(emptyBlock(1, hash1, testHash(0)))
	restarted := fixture.replacementScanner(t, "restarted", fixture.writer)
	if _, err := restarted.Provision(t.Context()); err != nil {
		t.Fatalf("provision with the reorg fence up: %v", err)
	}
	requireStep(t, restarted, OutcomeRewound, 1)
	requireStep(t, restarted, OutcomeBlock, 2)
}

// A node that cannot answer at boot is retried by the scanner, as under a running process, not refused.
func TestARestartKeepsACheckpointItsNodeCannotServeYet(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	hash1, hash2 := testHash(1), testHash(95)
	down := errors.New("node is down")
	fixture.source.mu.Lock()
	fixture.source.headsHook = func(context.Context) error { return down }
	fixture.source.mu.Unlock()
	fixture.source.setBlockError(1, down)

	restarted := fixture.replacementScanner(t, "restarted", fixture.writer)
	if boundary := provisionSeeingBoundary(t, restarted); boundary.Position != 1 || boundary.BlockHash != hash1 {
		t.Fatalf("preflight boundary = %+v, want the stored anchor", boundary)
	}
	if _, err := restarted.RunOnce(t.Context()); !errors.Is(err, down) || errors.Is(err, ErrHalted) {
		t.Fatalf("step on a node that is down = %v, want a retryable failure", err)
	}

	fixture.source.mu.Lock()
	fixture.source.headsHook = nil
	fixture.source.mu.Unlock()
	fixture.source.setBlock(emptyBlock(1, hash1, testHash(0)))
	fixture.source.setBlock(emptyBlock(2, hash2, hash1))
	fixture.source.setHeads(2, hash2)
	requireStep(t, restarted, OutcomeBlock, 2)
}
