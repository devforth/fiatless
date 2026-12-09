package runtime_test

import (
	"context"
	"strings"
	"testing"

	chainsolana "github.com/devforth/fiatless/application/backend/internal/chainsync/solana"
	solanaruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/solana/runtime"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	solanarpc "github.com/gagliardetto/solana-go/rpc"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

func atHeight(block *solanarpc.GetBlockResult, height uint64) *solanarpc.GetBlockResult {
	block.BlockHeight = &height
	return block
}

func storedHeights(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) string {
	t.Helper()
	var heights string
	if err := db.Raw(`SELECT COALESCE(string_agg(position || ':' || COALESCE(metadata->>'block_height', '-'), ','
		ORDER BY position), '') FROM chain_blocks WHERE blockchain_id = ? AND status = 'canonical'`,
		blockchainID).Row().Scan(&heights); err != nil {
		t.Fatal(err)
	}
	return heights
}

// Codex R01 (round 30 SOLANA review): the scanner stored each block's height as the node gave it, so one block
// labelled 151 heights past its parent made a payout's blockhash look dead while its transfer could still land.
// Heights advance by one per produced block: a skipped slot adds nothing, a parent-linked child adds exactly one.
func TestABlockWhoseHeightDoesNotFollowItsParentIsWaitedOnByName(t *testing.T) {
	jumped, same, followed := uint64(1001+151), uint64(1001), uint64(1002)
	for _, test := range []struct {
		name   string
		height *uint64
	}{
		{"151 heights past its parent", &jumped},
		{"its parent's height", &same},
		{"no height after a parent with one", nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			blockchainID := seedNetwork(t, db)
			node := &fakeRPC{
				slot: 100, genesis: clusterGenesis(t, solanaruntime.DevnetReference),
				blocks: map[uint64]*solanarpc.GetBlockResult{100: atHeight(slotBlock(0x10, 0x0f), 1000)},
			}
			bundle, err := solanaruntime.New(db, node, solanaruntime.Network{
				BlockchainID: blockchainID, Reference: solanaruntime.DevnetReference,
			}, testConfig("solana-block-height"))
			if err != nil || bundle == nil {
				t.Fatalf("compose the Solana runtime: %v", err)
			}
			if err := bundle.Provision(context.Background()); err != nil {
				t.Fatalf("provision: %v", err)
			}
			live := tasksByName(t, bundle, blockchainID)["canonical-solana-live"]
			// Slot 102 is skipped: the height still advances by one, from slot 101's block to slot 103's.
			node.blocks[101] = atHeight(slotBlock(0x11, 0x10), 1001)
			node.blocks[103] = slotBlock(0x13, 0x11)
			node.blocks[103].BlockHeight = test.height
			node.slot = 103

			err = live(context.Background())
			if err == nil || !strings.Contains(err.Error(), chainsolana.NodeHeightDiscontinuous) ||
				!strings.Contains(err.Error(), "SOLANA_NODE_URL") {
				t.Fatalf("the step must stop by name, naming the node to replace, got %v (stored heights %s)",
					err, storedHeights(t, db, blockchainID))
			}
			checkpoint := readCheckpoint(t, db, blockchainID)
			if checkpoint.Next != 103 || checkpoint.LastBlock != 101 || checkpoint.Halted ||
				checkpoint.LastError == nil || *checkpoint.LastError != chainsolana.NodeHeightDiscontinuous {
				t.Fatalf("slot 103 must be neither read nor skipped, its wait named: %+v", checkpoint)
			}
			if got := storedHeights(t, db, blockchainID); got != "100:1000,101:1001" {
				t.Fatalf("stored heights %s, want only the blocks read", got)
			}
			// A node that answers the block's own height: the scanner moves on.
			node.blocks[103].BlockHeight = &followed
			if err := live(context.Background()); err != nil {
				t.Fatalf("live task once the node answers the block's height: %v", err)
			}
			if got := storedHeights(t, db, blockchainID); got != "100:1000,101:1001,103:1002" {
				t.Fatalf("stored heights %s, want one more per produced block", got)
			}
			if checkpoint := readCheckpoint(t, db, blockchainID); checkpoint.Next != 104 || checkpoint.LastError != nil {
				t.Fatalf("the scanner did not move on: %+v", checkpoint)
			}
		})
	}
}

// A chain read before heights were recorded starts its count at the first block that has one.
func TestTheFirstHeightAfterAHeightlessParentIsTaken(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)
	node := &fakeRPC{
		slot: 100, genesis: clusterGenesis(t, solanaruntime.DevnetReference),
		blocks: map[uint64]*solanarpc.GetBlockResult{100: slotBlock(0x10, 0x0f)},
	}
	bundle, err := solanaruntime.New(db, node, solanaruntime.Network{
		BlockchainID: blockchainID, Reference: solanaruntime.DevnetReference,
	}, testConfig("solana-first-height"))
	if err != nil || bundle == nil {
		t.Fatalf("compose the Solana runtime: %v", err)
	}
	if err := bundle.Provision(context.Background()); err != nil {
		t.Fatalf("provision: %v", err)
	}
	node.blocks[101] = slotBlock(0x11, 0x10)
	node.blocks[102] = atHeight(slotBlock(0x12, 0x11), 5000)
	node.blocks[103] = atHeight(slotBlock(0x13, 0x12), 5001)
	node.slot = 103
	if err := tasksByName(t, bundle, blockchainID)["canonical-solana-live"](context.Background()); err != nil {
		t.Fatalf("live task: %v", err)
	}
	if got := storedHeights(t, db, blockchainID); got != "100:-,101:-,102:5000,103:5001" {
		t.Fatalf("stored heights %s", got)
	}
}
