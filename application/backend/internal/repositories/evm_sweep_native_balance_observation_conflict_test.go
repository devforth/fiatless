package repositories_test

import (
	"context"
	"encoding/binary"
	"errors"
	"github.com/ethereum/go-ethereum/common"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/evmsweep"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm/clause"
)

func TestEVMSweepNativeBalanceObservationRejectsConflictingReplay(t *testing.T) {
	t.Parallel()
	fixture := newNativeObservationFixture(t, "1")
	firstBalance := big.NewInt(1_000_000_000_000_000_000)
	first, replayed, err := fixture.store.ObserveNativeBalance(
		context.Background(), fixture.item.ID,
		nativeObservationNetwork(t, fixture, "primary-rpc", &fakeNativeBalanceNode{
			chainID: big.NewInt(8453), balance: firstBalance,
		}),
	)
	if err != nil || replayed {
		t.Fatalf("first native observation = replayed:%t err:%v", replayed, err)
	}

	_, replayed, err = fixture.store.ObserveNativeBalance(
		context.Background(), fixture.item.ID,
		nativeObservationNetwork(t, fixture, "backup-rpc", &fakeNativeBalanceNode{
			chainID: big.NewInt(8453), balance: big.NewInt(2_000_000_000_000_000_000),
		}),
	)
	if !errors.Is(err, evmsweep.ErrNativeObservationConflict) || replayed {
		t.Fatalf("conflicting replay = replayed:%t err:%v", replayed, err)
	}

	var rows []models.EVMSweepBalanceObservation
	if err := fixture.db.Where("evm_sweep_item_id = ?", fixture.item.ID).Find(&rows).Error; err != nil {
		t.Fatalf("load immutable native observation: %v", err)
	}
	if len(rows) != 1 || rows[0].ID != first.ID || rows[0].Provider != first.Provider ||
		rows[0].NodeBalanceAtomic.Coefficient().Cmp(firstBalance) != 0 {
		t.Fatalf("native observation changed after conflict: %+v", rows)
	}
}

func TestEVMSweepNativeBalanceObservationConcurrentReplay(t *testing.T) {
	t.Parallel()
	fixture := newNativeObservationFixture(t, "1")
	type result struct {
		observation models.EVMSweepBalanceObservation
		replayed    bool
		err         error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	for range 2 {
		network := nativeObservationNetwork(t, fixture, "primary-rpc", &fakeNativeBalanceNode{
			chainID: big.NewInt(8453), balance: big.NewInt(1_000_000_000_000_000_000),
		})
		go func() {
			<-start
			observation, replayed, err := fixture.store.ObserveNativeBalance(
				context.Background(), fixture.item.ID, network,
			)
			results <- result{observation: observation, replayed: replayed, err: err}
		}()
	}
	close(start)

	var observationID string
	replays := 0
	for range 2 {
		result := <-results
		if result.err != nil {
			t.Fatalf("concurrent native observation: %v", result.err)
		}
		if result.replayed {
			replays++
		}
		if observationID == "" {
			observationID = result.observation.ID.String()
		} else if result.observation.ID.String() != observationID {
			t.Fatalf("concurrent observation IDs = %s and %s", observationID, result.observation.ID)
		}
	}
	if replays != 1 {
		t.Fatalf("concurrent replay count = %d, want 1", replays)
	}

	var count int64
	if err := fixture.db.Model(&models.EVMSweepBalanceObservation{}).
		Where("evm_sweep_item_id = ?", fixture.item.ID).Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("concurrent observation count = %d, %v", count, err)
	}
}

func TestEVMSweepNativeBalanceObservationRejectsDifferentCheckpointReplay(t *testing.T) {
	t.Parallel()
	fixture := newNativeObservationFixture(t, "1")
	otherCheckpoint := fixture.checkpoint
	otherCheckpoint.ID = uuid.New()
	otherCheckpoint.Stream = "test:evm:native-observation:other"
	if err := fixture.db.Omit(clause.Associations).Create(&otherCheckpoint).Error; err != nil {
		t.Fatalf("create alternate checkpoint: %v", err)
	}
	atomic := testutil.MustParseExactAmount("1")
	forged := models.EVMSweepBalanceObservation{
		ID: nativeObservationTestID(
			fixture.item.ID, fixture.block.ID, fixture.policyID, 1,
		),
		EVMSweepItemID: fixture.item.ID, BlockchainID: fixture.asset.BlockchainID,
		CheckpointID: otherCheckpoint.ID, CheckpointVersion: fixture.checkpoint.Version,
		ConfirmationPolicyID: fixture.policyID, ConfirmationPolicyVersion: 1,
		BlockID: fixture.block.ID, BlockPosition: fixture.block.Position,
		BlockHash:     strings.ToLower(*fixture.block.BlockHash),
		SourceAddress: strings.ToLower(*fixture.wallet.Address),
		EIP155ChainID: eip155Fence(8453), Provider: "alternate-checkpoint-rpc",
		ConfirmedEffectsBalanceAtomic: atomic, NodeBalanceAtomic: atomic,
		ObservedAt: time.Now().UTC().Truncate(time.Microsecond),
	}
	if err := fixture.db.Omit(clause.Associations).Create(&forged).Error; err != nil {
		t.Fatalf("create alternate-checkpoint evidence: %v", err)
	}

	_, replayed, err := fixture.store.ObserveNativeBalance(
		context.Background(), fixture.item.ID,
		nativeObservationNetwork(t, fixture, "primary-rpc", &fakeNativeBalanceNode{
			chainID: big.NewInt(8453), balance: big.NewInt(1_000_000_000_000_000_000),
		}),
	)
	if !errors.Is(err, evmsweep.ErrNativeObservationConflict) || replayed {
		t.Fatalf("alternate checkpoint replay = replayed:%t err:%v", replayed, err)
	}
}

func nativeObservationTestID(itemID, blockID, policyID uuid.UUID, policyVersion int64) uuid.UUID {
	name := make([]byte, 0, 40)
	name = append(name, blockID[:]...)
	name = append(name, policyID[:]...)
	version := make([]byte, 8)
	binary.BigEndian.PutUint64(version, uint64(policyVersion))
	name = append(name, version...)
	return uuid.NewSHA1(itemID, name)
}

func TestEVMSweepNativeBalanceObservationRejectsFutureCheckpointVersionReplay(t *testing.T) {
	t.Parallel()
	fixture := newNativeObservationFixture(t, "1")
	atomic := testutil.MustParseExactAmount(fixture.confirmedRaw)
	forged := models.EVMSweepBalanceObservation{
		ID:             nativeObservationTestID(fixture.item.ID, fixture.block.ID, fixture.policyID, 1),
		EVMSweepItemID: fixture.item.ID, BlockchainID: fixture.asset.BlockchainID,
		CheckpointID:         fixture.checkpoint.ID,
		CheckpointVersion:    fixture.checkpoint.Version + 1,
		ConfirmationPolicyID: fixture.policyID, ConfirmationPolicyVersion: 1,
		BlockID: fixture.block.ID, BlockPosition: fixture.block.Position,
		BlockHash: *fixture.block.BlockHash, SourceAddress: fixture.item.SourceAddress,
		EIP155ChainID: eip155Fence(8453), Provider: "future-checkpoint-rpc",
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
