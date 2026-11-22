package confirmationworker

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	chainevm "fiatless/internal/chainsync/evm"
	"fiatless/internal/chainsync/scan"
)

// A forking node whose heads carry the finalized tag the test sets, as a load-balanced pool's backends answer it.
type taggingNode struct {
	*forkingNode[chainevm.Observation]
	mu        sync.Mutex
	finalized *scan.Head
}

func (n *taggingNode) Heads(ctx context.Context) (scan.Heads, error) {
	heads, err := n.forkingNode.Heads(ctx)
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.finalized != nil {
		finalized := *n.finalized
		heads.Finalized = &finalized
	}
	return heads, err
}

func (n *taggingNode) tag(position uint64, hash string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.finalized = &scan.Head{Position: position, Hash: hash}
}

// C-09 under a finalized_tag policy: a pool answering finalized at the deposit's height with another branch's hash
// confirms nothing; the same height with the canonical hash confirms it.
func TestAFinalizedTagFromAnotherBranchConfirmsNothing(t *testing.T) {
	f := seedEVMCustomersOn(t, "97")
	activatePolicy(t, f.db, f.blockchainID, "finalized_tag", nil, "finalized")
	deposit := chainevm.Observation{From: f.stranger, To: new(f.contract), ValueAtomic: "0",
		Logs:   []chainevm.LogObservation{erc20TransferLog(0, f.contract, f.stranger, f.customerB, 5_000_000)},
		TxHash: fmt.Sprintf("0x%064x", 0xc09), FeeAtomic: "21000000000000", Input: "0x", Succeeded: true}
	node := &taggingNode{forkingNode: &forkingNode[chainevm.Observation]{tip: 10, fork: "a", at: map[string]uint64{"a": 12},
		payload: []chainevm.Observation{deposit}, stamp: stampEVM, prefix: "0x",
		started: time.Now().UTC().Add(-time.Hour).Truncate(time.Second)}}
	_, run := bscScanner(t, f, node)
	node.tag(12, fmt.Sprintf("0x%064x", 12+0xb0b0000))
	node.move("a", 13)
	processor, err := NewProcessor(runtimeConnection(t, f.db), "tag-binding")
	if err != nil {
		t.Fatal(err)
	}
	confirm := evmConfirmation(processor, f.blockchainID)
	runPast(t, f.db, f.blockchainID, chainevm.Stream, 13, 6, run, bscLeaseWait)
	for range 2 {
		if _, err := confirm(); err != nil {
			t.Fatalf("a confirmation run: %v", err)
		}
	}
	if posted := postedFor(t, f.db, f.blockchainID, deposit.TxHash); posted.State == "confirmed" || posted.Roots != 0 {
		t.Fatalf("a finalized tag from another branch left the deposit %s with %d postings, want it unconfirmed",
			posted.State, posted.Roots)
	}

	node.tag(12, node.hash(12))
	if _, err := run(); err != nil {
		t.Fatalf("the scanner's run at the head: %v", err)
	}
	confirmWithin(t, confirm, 4, func() bool {
		posted := postedFor(t, f.db, f.blockchainID, deposit.TxHash)
		return posted.State == "confirmed" && posted.Roots == 1
	})
}
