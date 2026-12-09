package runtime_test

import (
	"context"
	"errors"
	"net/http"
	"testing"

	chainsolana "github.com/devforth/fiatless/application/backend/internal/chainsync/solana"
	solanaruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/solana/runtime"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/solana/solanatest"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	solanago "github.com/gagliardetto/solana-go"
	solanarpc "github.com/gagliardetto/solana-go/rpc"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Times out block reads, not header reads, of the slots it names, so a drain can stop right after committing a skip.
type timeoutRPC struct {
	*fakeRPC
	timeouts map[uint64]bool
}

func (f *timeoutRPC) GetBlockWithOpts(
	ctx context.Context, slot uint64, opts *solanarpc.GetBlockOpts,
) (*solanarpc.GetBlockResult, error) {
	if f.timeouts[slot] && opts != nil && opts.TransactionDetails != solanarpc.TransactionDetailsNone {
		return nil, errors.New("context deadline exceeded")
	}
	return f.fakeRPC.GetBlockWithOpts(ctx, slot, opts)
}

func (f *timeoutRPC) RPCCallWithCallback(
	ctx context.Context, method string, params []any, callback func(*http.Request, *http.Response) error,
) error {
	return solanatest.Serve(ctx, method, params, callback, f.GetBlockWithOpts)
}

type skippedSlotCheckpoint struct {
	Next      int64 `gorm:"column:next_position"`
	LastBlock int64 `gorm:"column:last_block_position"`
	Halted    bool  `gorm:"column:halted"`
}

func readSkippedSlotCheckpoint(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) skippedSlotCheckpoint {
	t.Helper()
	var checkpoint skippedSlotCheckpoint
	if err := db.Raw(`
		SELECT checkpoint.next_position, block.position AS last_block_position,
		       checkpoint.halted_at IS NOT NULL AS halted
		  FROM chain_sync_checkpoints AS checkpoint
		  JOIN chain_blocks AS block ON block.id = checkpoint.last_block_id
		 WHERE checkpoint.blockchain_id = ? AND checkpoint.stream = ?`,
		blockchainID, chainsolana.Stream).Scan(&checkpoint).Error; err != nil {
		t.Fatal(err)
	}
	return checkpoint
}

// Slot 100 anchors, 101 is empty, 102 pays a tracked address; the process stops right after the skip.
func TestASolanaRestartWhileTheCheckpointRestsOnASkippedSlotScansOn(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)
	payer, payee := solanago.NewWallet().PublicKey(), solanago.NewWallet().PublicKey()
	testutil.SeedCustodyRoot(t, db, uuid.New(), blockchainID, payee.String())
	node := &timeoutRPC{
		fakeRPC: &fakeRPC{
			slot: 100, genesis: clusterGenesis(t, solanaruntime.DevnetReference),
			blocks: map[uint64]*solanarpc.GetBlockResult{100: slotBlock(0x10, 0x0f)},
		},
		timeouts: map[uint64]bool{},
	}
	network := solanaruntime.Network{BlockchainID: blockchainID, Reference: solanaruntime.DevnetReference}
	first, err := solanaruntime.New(db, node, network, testConfig("solana-restart"))
	if err != nil || first == nil {
		t.Fatalf("compose Solana runtime: %v", err)
	}
	if err := first.Provision(context.Background()); err != nil {
		t.Fatalf("first provisioning: %v", err)
	}
	node.blocks[102] = slotBlock(0x12, 0x10, transfer(t, 0x77, payer, payee, 2_000_000_000, 5_000))
	node.blocks[103] = slotBlock(0x13, 0x12)
	node.slot = 103
	node.timeouts[102] = true
	if err := tasksByName(t, first, blockchainID)["canonical-solana-live"](context.Background()); err == nil {
		t.Fatal("premise: the timed-out read of slot 102 should end the drain")
	}
	if checkpoint := readSkippedSlotCheckpoint(t, db, blockchainID); checkpoint.Next != 102 || checkpoint.LastBlock != 100 {
		t.Fatalf("premise: the checkpoint should rest on the skipped slot 101: %+v", checkpoint)
	}
	delete(node.timeouts, 102)

	restarted, err := solanaruntime.New(db, node, network, testConfig("solana-restart"))
	if err != nil || restarted == nil {
		t.Fatalf("compose the restarted Solana runtime: %v", err)
	}
	if err := restarted.Provision(context.Background()); err != nil {
		t.Fatalf("the restart refused Solana while its checkpoint rests on a skipped slot: %v", err)
	}
	if err := tasksByName(t, restarted, blockchainID)["canonical-solana-live"](context.Background()); err != nil {
		t.Fatalf("live task after the restart: %v", err)
	}
	if checkpoint := readSkippedSlotCheckpoint(t, db, blockchainID); checkpoint.Next != 104 || checkpoint.Halted {
		t.Fatalf("the restarted scanner did not go on: %+v", checkpoint)
	}
	var ingested int64
	if err := db.Model(&models.ChainTransaction{}).Where("blockchain_id = ? AND tx_hash = ?",
		blockchainID, signatureHash(0x77)).Count(&ingested).Error; err != nil || ingested != 1 {
		t.Fatalf("the payment at slot 102 ingested %d times (%v), want once", ingested, err)
	}
}
