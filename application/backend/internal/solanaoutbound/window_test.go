package solanaoutbound

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"testing"
	"time"

	"fiatless/internal/testutil"

	"github.com/btcsuite/btcd/address/v2/base58"
	"github.com/gagliardetto/solana-go"
	solanarpc "github.com/gagliardetto/solana-go/rpc"
	"github.com/google/uuid"
	"gorm.io/gorm"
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

// Signs as ed25519 does: the same plan, the same bytes.
type planSigner struct{ address string }

func (s planSigner) Address() string { return s.address }

func (s planSigner) Sign(plan TransferPlan) (string, string, error) {
	digest := sha256.Sum256(fmt.Appendf(nil, "%+v", plan))
	return base64.StdEncoding.EncodeToString(digest[:]), base58.Encode(append(digest[:], digest[:]...)), nil
}

// A node whose blockhash moves only when the test says so.
type stillBlockhashNode struct {
	*treasuryNode
	blockhash string
}

func (n *stillBlockhashNode) Window(context.Context) (BlockhashWindow, error) {
	return BlockhashWindow{Blockhash: n.blockhash, CurrentHeight: 100_000, LastValidBlockHeight: 100_100}, nil
}

// Two payouts alike signed under one blockhash are the same bytes: the second waits, uncharged, never taking the
// first's, and signs its own once the blockhash moves.
func TestTwoPayoutsAlikeUnderABlockhashThatHasNotMovedNeverShareBytes(t *testing.T) {
	f := newFixture(t)
	twin := f.seedWithdrawal(t, f.assetID, 1, destinationPubkey)
	node := &stillBlockhashNode{treasuryNode: &treasuryNode{treasury: fundedTreasury}, blockhash: testBlockhash}
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := NewStore(runtime)
		if err != nil {
			t.Fatal(err)
		}
		worker, err := NewWorker(store, node, planSigner{address: sourcePubkey}, WorkerConfig{
			Owner: "solana-twins", NetworkIDs: []uuid.UUID{f.blockchainID},
			LeaseDuration: time.Minute, FeeLamports: testFee, ProviderID: "solana-rpc",
		})
		if err != nil {
			t.Fatal(err)
		}
		for cycle := 1; cycle <= 3; cycle++ {
			if err := worker.ProcessNext(context.Background()); err != nil {
				t.Fatalf("cycle %d under one blockhash: %v", cycle, err)
			}
		}
		const state = `SELECT status || '/' || attempt_count || '/' || COALESCE(last_error, '-') || '/' ||
			(SELECT count(*) FROM signed_transaction_intents WHERE withdrawal_id = w.id) FROM withdrawals AS w WHERE id = ?`
		if got := f.scalar(t, state, f.withdrawalID); got != "broadcast/1/-/1" {
			t.Fatalf("the first payout is %s, want broadcast/1/-/1", got)
		}
		if got := f.scalar(t, state, twin); got != "queued/0/blockhash_unavailable/0" {
			t.Fatalf("the twin is %s under the blockhash the first signed with, want queued/0/blockhash_unavailable/0",
				got)
		}
		node.blockhash = "4uQeVj5tqViQh7yWWGStvkEG1Zmhx6uasJtWCJziofM"
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("the cycle once the blockhash moved: %v", err)
		}
		if got := f.scalar(t, `SELECT w.status || '/' || w.attempt_count || '/' || (w.tx_hash = first.tx_hash)
			FROM withdrawals AS w, withdrawals AS first WHERE w.id = ? AND first.id = ?`, twin, f.withdrawalID); got !=
			"broadcast/1/false" {
			t.Fatalf("the twin is %s once the blockhash moved, want broadcast/1/false: its own bytes", got)
		}
	})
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
