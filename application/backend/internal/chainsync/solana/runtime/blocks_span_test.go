package runtime_test

import (
	"context"
	"errors"
	"testing"

	chainsolana "github.com/devforth/fiatless/application/backend/internal/chainsync/solana"
	solanaruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/solana/runtime"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	solanarpc "github.com/gagliardetto/solana-go/rpc"
	"github.com/gagliardetto/solana-go/rpc/jsonrpc"
)

// A plan whose getBlocks answers 5 slots at most, as QuickNode's free plan did.
type fiveSlotPlan struct{ *fakeRPC }

func (p fiveSlotPlan) GetBlocks(
	ctx context.Context, start uint64, end *uint64, commitment solanarpc.CommitmentType,
) (solanarpc.BlocksResult, error) {
	if end != nil && *end-start > 5 {
		return nil, &jsonrpc.RPCError{Code: -32615, Message: "getBlocks is limited to a 5 range"}
	}
	return p.fakeRPC.GetBlocks(ctx, start, end, commitment)
}

// Start leaves Solana out before anything is written: the scanner would otherwise wait on its first skipped slot.
func TestProvisionRefusesAPlanThatCapsTheBlocksSpan(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)
	node := fiveSlotPlan{&fakeRPC{
		slot:    100,
		genesis: clusterGenesis(t, solanaruntime.DevnetReference),
		blocks:  map[uint64]*solanarpc.GetBlockResult{100: slotBlock(0x10, 0x0f)},
	}}
	bundle, err := solanaruntime.New(db, node, solanaruntime.Network{
		BlockchainID: blockchainID, Reference: solanaruntime.DevnetReference,
	}, testConfig("solana-capped-plan"))
	if err != nil {
		t.Fatalf("compose Solana runtime: %v", err)
	}
	if err := bundle.Provision(context.Background()); !errors.Is(err, chainsolana.ErrBlocksSpanRefused) {
		t.Fatalf("provision returned %v, want ErrBlocksSpanRefused", err)
	}
	if bundle.Ready() || len(bundle.Tasks()) != 0 {
		t.Fatal("a runtime that refused its node's plan still contributed tasks")
	}
	var written int64
	if err := db.Raw(`SELECT (SELECT count(*) FROM chain_runtime_identities WHERE blockchain_id = ?) +
		(SELECT count(*) FROM chain_sync_checkpoints WHERE blockchain_id = ?)`, blockchainID, blockchainID).
		Row().Scan(&written); err != nil {
		t.Fatal(err)
	}
	if written != 0 {
		t.Fatalf("%d identity or checkpoint rows after a refused plan, want 0", written)
	}
}
