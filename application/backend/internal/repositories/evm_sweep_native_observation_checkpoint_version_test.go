package repositories_test

import (
	"errors"
	"math/big"
	"testing"

	"fiatless/internal/evmsweep"
	"fiatless/internal/ledger"
	"fiatless/internal/models"

	"github.com/ethereum/go-ethereum/common"
	"gorm.io/gorm/clause"
)

func TestEVMSweepNativeBalanceObservationRejectsFutureCheckpointVersionReplay(t *testing.T) {
	fixture := newNativeObservationFixture(t, "1")
	atomic := ledger.MustParseExactAmount(fixture.confirmedRaw)
	forged := models.EVMSweepBalanceObservation{
		ID:             nativeObservationTestID(fixture.item.ID, fixture.block.ID, fixture.policyID, 1),
		EVMSweepItemID: fixture.item.ID, BlockchainID: fixture.asset.BlockchainID,
		CheckpointID:         fixture.checkpoint.ID,
		CheckpointVersion:    fixture.checkpoint.Version + 1,
		ConfirmationPolicyID: fixture.policyID, ConfirmationPolicyVersion: 1,
		BlockID: fixture.block.ID, BlockPosition: fixture.block.Position,
		BlockHash: *fixture.block.BlockHash, SourceAddress: fixture.item.SourceAddress,
		EIP155ChainID: models.EIP155Fence(8453), Provider: "future-checkpoint-rpc",
		ConfirmedEffectsBalanceAtomic: atomic, NodeBalanceAtomic: atomic,
		ObservedAt: databaseClock(t, fixture.db),
	}
	if err := fixture.db.Omit(clause.Associations).Create(&forged).Error; err != nil {
		t.Fatalf("seed future-version native observation: %v", err)
	}

	node := &fakeNativeBalanceNode{
		chainID: big.NewInt(8453), balance: atomic.Coefficient(),
		wantHash: common.HexToHash(*fixture.block.BlockHash),
	}
	_, replayed, err := fixture.store.ObserveNativeBalance(
		t.Context(), fixture.item.ID,
		nativeObservationNetwork(t, fixture, "current-checkpoint-rpc", node),
	)
	if !errors.Is(err, evmsweep.ErrNativeObservationConflict) || replayed {
		t.Fatalf("future-version native replay = replayed:%t err:%T %v", replayed, err, err)
	}
	if node.chainCalls != 1 || node.balanceCalls != 1 {
		t.Fatalf("future-version native replay RPC calls = chain:%d balance:%d",
			node.chainCalls, node.balanceCalls)
	}

	var rows []models.EVMSweepBalanceObservation
	if err := fixture.db.Where("evm_sweep_item_id = ?", fixture.item.ID).Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].ID != forged.ID ||
		rows[0].CheckpointVersion != forged.CheckpointVersion ||
		rows[0].Provider != forged.Provider {
		t.Fatalf("future-version native observation mutated: %+v", rows)
	}
}
