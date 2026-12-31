package scan

import (
	"context"
	"errors"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// One backend of a pool answers one header from another branch: the walk finds no common block and halts. Once the halt
// is cleared, the headers are read again and the rewind lands.
func TestAClearedHaltReadsTheWholeWalkAgain(t *testing.T) {
	fixture, node := newWalkFixture(t, 10) // blocks 10 to 13 replaced: 4 deep
	node.perRun = 100
	fixture.config.MaxReorgDepth = 4
	scanner := node.scanner(t, fixture, "scanner-a")
	good := node.blocks[9]
	node.setBlock(emptyBlock(9, testHash(909), testHash(908)))
	node.left = 100
	if _, err := scanner.RunOnce(context.Background()); !errors.Is(err, ErrHalted) {
		t.Fatalf("premise: a wrong header at the ancestor = %v, want the halt", err)
	}
	node.setBlock(good)
	testutil.MustExec(t, fixture.db, `UPDATE chain_sync_checkpoints SET halted_at = NULL, halt_reason = NULL`)
	node.left = 100
	result, err := scanner.RunOnce(context.Background())
	if err != nil || result.Outcome != OutcomeRewound || result.NextPosition != 10 {
		t.Fatalf("after the clear = %+v, %v; want the rewind to block 9", result, err)
	}
}

// As above on an install that stores fewer blocks than the depth it follows: the walk halts at the oldest stored block.
func TestAHaltClearedAtTheOldestStoredBlockReadsTheWholeWalkAgain(t *testing.T) {
	fixture, node := newWalkFixture(t, 2) // blocks 2 to 13 replaced, 16 followed; block 1 is the oldest stored
	node.perRun = 100
	scanner := node.scanner(t, fixture, "scanner-a")
	good := node.blocks[1]
	node.setBlock(emptyBlock(1, testHash(901), testHash(900)))
	node.left = 100
	if _, err := scanner.RunOnce(context.Background()); !errors.Is(err, ErrHalted) {
		t.Fatalf("premise: a wrong header at the oldest stored block = %v, want the halt", err)
	}
	node.setBlock(good)
	testutil.MustExec(t, fixture.db, `UPDATE chain_sync_checkpoints SET halted_at = NULL, halt_reason = NULL`)
	node.left = 100
	result, err := scanner.RunOnce(context.Background())
	if err != nil || result.Outcome != OutcomeRewound || result.NextPosition != 2 {
		t.Fatalf("after the clear = %+v, %v; want the rewind to block 1", result, err)
	}
}
