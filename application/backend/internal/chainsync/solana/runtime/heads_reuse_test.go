package runtime_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	chainsolana "github.com/devforth/fiatless/application/backend/internal/chainsync/solana"
	solanaruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/solana/runtime"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	solanarpc "github.com/gagliardetto/solana-go/rpc"
)

type headCountingRPC struct {
	*fakeRPC
	heads atomic.Int64
}

func (r *headCountingRPC) GetLatestBlockhash(
	ctx context.Context, commitment solanarpc.CommitmentType,
) (*solanarpc.GetLatestBlockhashResult, error) {
	r.heads.Add(1)
	return r.fakeRPC.GetLatestBlockhash(ctx, commitment)
}

// D-SOL-1 (SOL-25): a head read before every block capped the scanner below devnet's slot rate; below the head the
// composed Solana scanner reuses the one it read, for up to a second.
func TestTheLiveScannerReadsTheHeadOnceASecondBelowIt(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)
	node := &headCountingRPC{fakeRPC: &fakeRPC{
		slot: 100, genesis: clusterGenesis(t, solanaruntime.DevnetReference),
		blocks: map[uint64]*solanarpc.GetBlockResult{100: slotBlock(100, 99)},
	}}
	bundle, err := solanaruntime.New(db, node, solanaruntime.Network{
		BlockchainID: blockchainID, Reference: solanaruntime.DevnetReference,
	}, testConfig("solana-heads-reuse"))
	if err != nil {
		t.Fatal(err)
	}
	if err := bundle.Provision(context.Background()); err != nil {
		t.Fatalf("provision: %v", err)
	}
	const behind = 120
	for position := uint64(101); position <= 100+behind; position++ {
		node.blocks[position] = slotBlock(byte(position), byte(position-1))
	}
	node.slot = 100 + behind
	node.heads.Store(0)

	started := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	if err := tasksByName(t, bundle, blockchainID)["canonical-solana-live"](ctx); err != nil {
		t.Fatalf("the live run: %v", err)
	}
	var checkpoint models.ChainSyncCheckpoint
	if err := db.First(&checkpoint, "blockchain_id = ? AND stream = ?", blockchainID, chainsolana.Stream).
		Error; err != nil {
		t.Fatal(err)
	}
	took := time.Since(started)
	t.Logf("%d blocks in %s with %d head reads", behind, took.Round(time.Millisecond), node.heads.Load())
	if checkpoint.NextPosition != 100+behind+1 {
		t.Fatalf("the run reached position %d, want the head %d", checkpoint.NextPosition-1, 100+behind)
	}
	// One read a second while below the head, and one at the tip to see nothing newer.
	if reads, most := node.heads.Load(), int64(took/time.Second)+3; reads > most {
		t.Fatalf("%d head reads for %d blocks in %s, want at most %d: one a second below the head", reads, behind,
			took.Round(time.Millisecond), most)
	}
}
