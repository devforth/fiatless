package solanaoutbound

import (
	"context"
	"testing"

	"github.com/gagliardetto/solana-go"
	solanarpc "github.com/gagliardetto/solana-go/rpc"
)

// Two backends behind one endpoint: the blockhash from one at height h, the height from one at h-1.
type laggingHeightRPC struct {
	RPC
	height uint64
}

func (r *laggingHeightRPC) GetLatestBlockhash(
	context.Context, solanarpc.CommitmentType,
) (*solanarpc.GetLatestBlockhashResult, error) {
	return &solanarpc.GetLatestBlockhashResult{Value: &solanarpc.LatestBlockhashResult{
		Blockhash: solana.MustHashFromBase58(testBlockhash), LastValidBlockHeight: r.height + maxBlockhashWindow,
	}}, nil
}

func (r *laggingHeightRPC) GetBlockHeight(context.Context, solanarpc.CommitmentType) (uint64, error) {
	return r.height - 1, nil
}

type windowFromRPC struct {
	*treasuryNode
	rpc *NodeRPC
}

func (n *windowFromRPC) Window(ctx context.Context) (BlockhashWindow, error) {
	return n.rpc.Window(ctx)
}

// An expiry height with no block height 150 below it is the node's failure, not a window to sign in.
func TestAWindowWithNoHeightBelowItsExpiryIsRefused(t *testing.T) {
	for height, refused := range map[uint64]bool{0: true, 1: false} {
		rpc, err := NewNodeRPC(&laggingHeightRPC{height: height}, "")
		if err != nil {
			t.Fatal(err)
		}
		window, err := rpc.Window(context.Background())
		if (err != nil) != refused || !refused && window.CurrentHeight != height {
			t.Fatalf("expiry height %d: window %+v, error %v; want refused %t", height+maxBlockhashWindow,
				window, err, refused)
		}
	}
}

func TestABackendABlockBehindDoesNotSpendThePayoutsAttempt(t *testing.T) {
	rpc, err := NewNodeRPC(&laggingHeightRPC{height: 200_000}, "")
	if err != nil {
		t.Fatal(err)
	}
	f := newFixture(t)
	node := &windowFromRPC{treasuryNode: &treasuryNode{treasury: fundedTreasury}, rpc: rpc}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("the payout's cycle: %v", err)
		}
	})
	got := f.scalar(t, `
		SELECT status || '/' || attempt_count || '/' ||
		       (SELECT intent.signed_at_block_height || '-' || intent.last_valid_block_height
		          FROM solana_transaction_intents AS intent WHERE intent.withdrawal_id = w.id)
		  FROM withdrawals AS w WHERE id = ?`, f.withdrawalID)
	if want := "broadcast/1/200000-200150"; got != want || node.sent != 1 {
		t.Fatalf("status/attempts/window = %s with %d sends, want %s with one", got, node.sent, want)
	}
}
