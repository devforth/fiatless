package scan

import (
	"context"
	"errors"
	"testing"
	"time"
)

// Answers perRun headers a run, then nothing until the run ends: a node, or its request limit, too slow for the walk
// back over a whole reorg inside one run.
type rationedHeaders struct {
	*fakeSource
	perRun, left int
	lowest       uint64
}

func (s *rationedHeaders) Header(ctx context.Context, position uint64) (BlockHeader, error) {
	if s.left == 0 {
		<-ctx.Done()
		return BlockHeader{}, ctx.Err()
	}
	s.left--
	s.lowest = min(s.lowest, position)
	return s.fakeSource.Header(ctx, position)
}

const walkedDepth, walkedPerRun = 12, 5 // three runs of headers

// The scanner holds blocks 1 to 13; the node then holds another chain from first on, up to block 14.
func newWalkFixture(t *testing.T, first uint64) (scannerFixture, *rationedHeaders) {
	t.Helper()
	fixture := newScannerFixture(t, 16, nil)
	for position := uint64(2); position <= walkedDepth+1; position++ {
		fixture.source.setHeads(position, testHash(int(position)))
		fixture.source.setBlock(emptyBlock(position, testHash(int(position)), testHash(int(position-1))))
		if result, err := fixture.scanner.RunOnce(context.Background()); err != nil || result.Outcome != OutcomeBlock {
			t.Fatalf("premise: block %d = %+v, %v", position, result, err)
		}
	}
	node := &rationedHeaders{fakeSource: fixture.source, perRun: walkedPerRun, lowest: walkedDepth + 2}
	node.fork(first, 100)
	return fixture, node
}

// Replaces the node's blocks from first on; below it the chain is the scanner's.
func (s *rationedHeaders) fork(first uint64, branch int) {
	parent := testHash(int(first - 1))
	for position := uint64(2); position <= walkedDepth+2; position++ {
		if position < first {
			s.setBlock(emptyBlock(position, testHash(int(position)), testHash(int(position-1))))
			continue
		}
		hash := testHash(branch + int(position))
		s.setBlock(emptyBlock(position, hash, parent))
		parent = hash
	}
	s.setHeads(walkedDepth+2, parent)
}

func (s *rationedHeaders) scanner(t *testing.T, fixture scannerFixture, owner string) *Scanner[testObservation] {
	t.Helper()
	config := fixture.config
	config.Owner = owner
	scanner, err := NewScanner(fixture.db, s, fixture.decoder, fixture.writer, config)
	if err != nil {
		t.Fatal(err)
	}
	return scanner
}

func (s *rationedHeaders) run(t *testing.T, scanner *Scanner[testObservation]) (Result, bool) {
	t.Helper()
	s.left = s.perRun
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	result, err := scanner.RunOnce(ctx)
	if err != nil && !errors.Is(err, ErrStepInterrupted) {
		t.Fatalf("a run = %v, want it cut by its own time", err)
	}
	return result, err == nil
}

// A rewind whose walk back needs more header reads than one run allows still ends: each run goes on where the last
// one stopped, so the network does not wait for ever on a reorg inside its depth.
func TestAReorgWalkLongerThanOneRunEndsInTheNextRuns(t *testing.T) {
	fixture, node := newWalkFixture(t, 2)
	scanner := node.scanner(t, fixture, "scanner-a")
	const runs = 12 // four times what the walk needs
	for run := 1; run <= runs; run++ {
		if result, done := node.run(t, scanner); done {
			if result.Outcome != OutcomeRewound || result.ReorgDepth != walkedDepth || result.NextPosition != 2 {
				t.Fatalf("run %d = %+v, want a rewind of %d blocks to block 1", run, result, walkedDepth)
			}
			t.Logf("rewound in run %d", run)
			return
		}
	}
	t.Fatalf("a %d-block reorg, inside the %d followed, is not rewound after %d runs of %d headers each: every run read "+
		"down to block %d again, and block 1, the common ancestor, was never asked for",
		walkedDepth, fixture.config.MaxReorgDepth, runs, walkedPerRun, node.lowest)
}

// The node's chain moves again between two runs, now replacing only blocks 7 to 13: what the last run found of the
// other fork no longer holds, and the rewind stops at block 6, not below it.
func TestAReorgWalkBeginsAgainWhenTheNodesChainMoves(t *testing.T) {
	fixture, node := newWalkFixture(t, 2)
	scanner := node.scanner(t, fixture, "scanner-a")
	for range 2 {
		if result, done := node.run(t, scanner); done {
			t.Fatalf("premise: the first fork's walk ended early: %+v", result)
		}
	}
	node.fork(7, 200)
	for range 4 {
		if result, done := node.run(t, scanner); done {
			if result.Outcome != OutcomeRewound || result.ReorgDepth != 7 || result.NextPosition != 7 {
				t.Fatalf("after the chain moved = %+v, want a rewind of 7 blocks to block 6", result)
			}
			return
		}
	}
	t.Fatal("the second fork's 7-block walk did not end in four runs of 5 headers")
}

// Two replicas take the lease in turn, and one of them restarts: each goes on from its own walk, so it still ends.
func TestAReorgWalkEndsWhileReplicasTakeTurns(t *testing.T) {
	fixture, node := newWalkFixture(t, 2)
	first, second := node.scanner(t, fixture, "scanner-a"), node.scanner(t, fixture, "scanner-b")
	for run := range 8 {
		if run == 2 {
			second = node.scanner(t, fixture, "scanner-b2")
		}
		scanner := first
		if run%2 == 1 {
			scanner = second
		}
		if result, done := node.run(t, scanner); done {
			if result.Outcome != OutcomeRewound || result.NextPosition != 2 {
				t.Fatalf("run %d = %+v, want the rewind to block 1", run+1, result)
			}
			return
		}
	}
	t.Fatal("two replicas in turn did not end a three-run walk in eight runs")
}
