package scan

import (
	"context"
	"errors"
	"testing"
)

// A node whose head is further below the checkpoint than any rewind the scanner follows, and is not the block the
// network committed there, holds no chain this checkpoint is on (an XRPL testnet restarted at ledger 7 under a
// checkpoint of 22.6M): the network halts by name. A node merely behind on the same chain, or within the rewind depth,
// waits as before.
func TestANodeFarBelowTheCheckpointOnAnotherChainHaltsTheNetwork(t *testing.T) {
	for _, test := range []struct {
		name     string
		position uint64
		hash     string
		halts    bool
	}{
		{"a node reset to its genesis", 3, testHash(0xdead), true},
		{"a node behind on the same chain", 3, testHash(3), false},
		{"a node on another branch within the rewind depth", 9, testHash(0xbeef), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newScannerFixture(t, 2, nil)
			for position := uint64(2); position <= 10; position++ {
				fixture.source.setBlock(emptyBlock(position, testHash(int(position)), testHash(int(position)-1)))
				fixture.source.setHeads(position, testHash(int(position)))
				if _, err := fixture.scanner.RunOnce(context.Background()); err != nil {
					t.Fatalf("scan block %d: %v", position, err)
				}
			}
			fixture.source.setHeads(test.position, test.hash)
			_, err := fixture.scanner.RunOnce(context.Background())
			checkpoint := fixture.checkpoint(t)
			if test.halts {
				if !errors.Is(err, ErrHalted) || checkpoint.HaltReason == nil ||
					*checkpoint.HaltReason != NodeHeadBelowCheckpoint || checkpoint.NextPosition != 11 {
					t.Fatalf("RunOnce = %v, checkpoint halted %v at %d, want %s at 11", err, checkpoint.HaltReason,
						checkpoint.NextPosition, NodeHeadBelowCheckpoint)
				}
				return
			}
			if err == nil || errors.Is(err, ErrHalted) || checkpoint.HaltedAt != nil || checkpoint.LastError == nil ||
				*checkpoint.LastError != "node_head_behind_checkpoint" {
				t.Fatalf("RunOnce = %v, checkpoint halted %v, last error %v, want a wait as node_head_behind_checkpoint",
					err, checkpoint.HaltReason, checkpoint.LastError)
			}
		})
	}
}
