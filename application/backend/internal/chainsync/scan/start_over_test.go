package scan

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// A network started over has no checkpoint: its next start anchors at the node's head as a first start does, never at
// the block it last read, and its first scan reads on from there.
func TestANetworkStartedOverScansOnFromTheNodesHead(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	f := newProvisionFixture(t, db, uuid.New(), 10, 910, true)
	results, err := ProvisionAll(context.Background(), f.scanner)
	if err != nil {
		t.Fatal(err)
	}
	assertProvisionResult(t, results[0], 10)

	var removed string
	if err := db.Raw(`SELECT public.purge_network_data(?, true)::text`, f.blockchainID).Row().Scan(&removed); err != nil {
		t.Fatalf("start the network over: %v", err)
	}
	if removed != `{"chain_blocks": 1, "chain_sync_checkpoints": 1}` {
		t.Fatalf("removed %s, want the anchor block and the checkpoint", removed)
	}

	// The node moved on while the network was halted.
	head := Head{Position: 20, Hash: testHash(920)}
	f.source.mu.Lock()
	f.source.heads.Observed, f.source.heads.Safe, f.source.heads.Finalized = head, &head, &head
	f.source.blocks[20] = emptyBlock(20, head.Hash, testHash(919))
	f.source.blocks[21] = emptyBlock(21, testHash(921), head.Hash)
	f.source.mu.Unlock()

	results, err = ProvisionAll(context.Background(), f.scanner)
	if err != nil {
		t.Fatal(err)
	}
	assertProvisionResult(t, results[0], 20)
	if _, err := f.scanner.RunOnce(context.Background()); err != nil {
		t.Fatalf("the first scan after starting over: %v", err)
	}
	var positions []int64
	if err := db.Model(&models.ChainBlock{}).Where("blockchain_id = ?", f.blockchainID).Order("position").
		Pluck("position", &positions).Error; err != nil {
		t.Fatal(err)
	}
	if len(positions) == 0 || positions[0] != 20 {
		t.Fatalf("blocks read after starting over: %v, want the node's head first", positions)
	}
}
