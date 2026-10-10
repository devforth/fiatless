package repositories_test

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/evmsweep"
	"fiatless/internal/models"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func TestEVMSweepNativeBalanceObservationSelectsCountReferenceOffByOne(t *testing.T) {
	fixture := newNativeObservationFixture(t, "1")
	blocks := seedNativeObservationReferenceBlocks(
		t, fixture, 4, 2, models.ChainFinalityConfirmed,
	)
	setNativeObservationReferenceCheckpoint(t, fixture, blocks, 4, 2, false, false)
	required := int64(3)
	policyID := activateNativeObservationReferencePolicy(
		t, fixture, models.ConfirmationPolicyModeCount, &required, nil,
	)
	reference := blocks[2]
	node := &fakeNativeBalanceNode{
		chainID: big.NewInt(8453), balance: big.NewInt(1_000_000_000_000_000_000),
		wantHash: common.HexToHash(*reference.BlockHash),
	}

	observed, replayed, err := fixture.store.ObserveNativeBalance(
		context.Background(), fixture.item.ID,
		nativeObservationNetwork(t, fixture, "count-reference-rpc", node),
	)
	if err != nil || replayed || observed.ConfirmationPolicyID != policyID ||
		observed.BlockID != reference.ID || observed.BlockPosition != reference.Position ||
		observed.BlockHash != strings.ToLower(*reference.BlockHash) || node.balanceCalls != 1 {
		t.Fatalf("count reference observation = %+v replayed:%t calls:%d err:%v",
			observed, replayed, node.balanceCalls, err)
	}
}

func TestEVMSweepNativeBalanceObservationSelectsSafeTagReferenceFinality(t *testing.T) {
	for _, finality := range []models.ChainFinality{
		models.ChainFinalityProvisional,
		models.ChainFinalityConfirmed,
		models.ChainFinalityFinalized,
	} {
		t.Run(string(finality), func(t *testing.T) {
			fixture := newNativeObservationFixture(t, "1")
			blocks := seedNativeObservationReferenceBlocks(t, fixture, 3, 2, finality)
			setNativeObservationReferenceCheckpoint(
				t, fixture, blocks, 3, 2, true, finality == models.ChainFinalityFinalized,
			)
			target := models.ConfirmationPhaseSafe
			policyID := activateNativeObservationReferencePolicy(
				t, fixture, models.ConfirmationPolicyModeSafeTag, nil, &target,
			)
			reference := blocks[2]
			node := &fakeNativeBalanceNode{
				chainID: big.NewInt(8453), balance: big.NewInt(1_000_000_000_000_000_000),
				wantHash: common.HexToHash(*reference.BlockHash),
			}

			observed, replayed, err := fixture.store.ObserveNativeBalance(
				context.Background(), fixture.item.ID,
				nativeObservationNetwork(t, fixture, "safe-reference-rpc", node),
			)
			if err != nil || replayed || observed.ConfirmationPolicyID != policyID ||
				observed.BlockID != reference.ID || observed.BlockPosition != reference.Position ||
				observed.BlockHash != strings.ToLower(*reference.BlockHash) || node.balanceCalls != 1 {
				t.Fatalf("safe-tag reference observation = %+v replayed:%t calls:%d err:%v",
					observed, replayed, node.balanceCalls, err)
			}
		})
	}
}

func TestEVMSweepNativeBalanceObservationFinalizedTagRequiresFinalizedReference(t *testing.T) {
	for _, finality := range []models.ChainFinality{
		models.ChainFinalityProvisional,
		models.ChainFinalityConfirmed,
		models.ChainFinalityFinalized,
	} {
		t.Run(string(finality)+" stored block finality", func(t *testing.T) {
			fixture := newNativeObservationFixture(t, "1")
			blocks := seedNativeObservationReferenceBlocks(t, fixture, 3, 2, finality)
			setNativeObservationReferenceCheckpoint(t, fixture, blocks, 3, 2, true, true)
			target := models.ConfirmationPhaseFinalized
			policyID := activateNativeObservationReferencePolicy(
				t, fixture, models.ConfirmationPolicyModeFinalizedTag, nil, &target,
			)
			reference := blocks[2]
			node := &fakeNativeBalanceNode{
				chainID: big.NewInt(8453), balance: big.NewInt(1_000_000_000_000_000_000),
				wantHash: common.HexToHash(*reference.BlockHash),
			}

			observed, replayed, err := fixture.store.ObserveNativeBalance(
				context.Background(), fixture.item.ID,
				nativeObservationNetwork(t, fixture, "finalized-reference-rpc", node),
			)
			if err != nil || replayed || observed.ConfirmationPolicyID != policyID ||
				observed.BlockID != reference.ID || observed.BlockPosition != reference.Position ||
				observed.BlockHash != strings.ToLower(*reference.BlockHash) || node.balanceCalls != 1 {
				t.Fatalf("finalized-tag reference observation = %+v replayed:%t calls:%d err:%v",
					observed, replayed, node.balanceCalls, err)
			}
		})
	}

	t.Run("missing finalized checkpoint head", func(t *testing.T) {
		fixture := newNativeObservationFixture(t, "1")
		blocks := seedNativeObservationReferenceBlocks(
			t, fixture, 3, 2, models.ChainFinalityProvisional,
		)
		setNativeObservationReferenceCheckpoint(t, fixture, blocks, 3, 2, true, false)
		target := models.ConfirmationPhaseFinalized
		activateNativeObservationReferencePolicy(
			t, fixture, models.ConfirmationPolicyModeFinalizedTag, nil, &target,
		)
		node := &fakeNativeBalanceNode{
			chainID: big.NewInt(8453), balance: big.NewInt(1_000_000_000_000_000_000),
		}
		_, _, err := fixture.store.ObserveNativeBalance(
			context.Background(), fixture.item.ID,
			nativeObservationNetwork(t, fixture, "finalized-reference-rpc", node),
		)
		if !errors.Is(err, evmsweep.ErrCheckpointUnavailable) ||
			node.chainCalls != 0 || node.balanceCalls != 0 {
			t.Fatalf("missing finalized checkpoint head = chain:%d balance:%d err:%v",
				node.chainCalls, node.balanceCalls, err)
		}
	})
}

// The reference moves back below its still-canonical block during the RPC: back-pressure, and nothing is written.
func TestEVMSweepNativeBalanceObservationRejectsReferenceRegressionDuringRPC(t *testing.T) {
	tests := []struct {
		name       string
		mode       models.ConfirmationPolicyMode
		required   *int64
		target     *models.ConfirmationPhase
		initialSet func(*testing.T, nativeObservationFixture, map[int64]models.ChainBlock)
		regress    func(*testing.T, nativeObservationFixture, map[int64]models.ChainBlock)
	}{
		{
			name: "count", mode: models.ConfirmationPolicyModeCount,
			required: pointerToInt64(2),
			initialSet: func(t *testing.T, fixture nativeObservationFixture, blocks map[int64]models.ChainBlock) {
				setNativeObservationReferenceCheckpoint(t, fixture, blocks, 3, 2, false, false)
			},
			regress: func(t *testing.T, fixture nativeObservationFixture, blocks map[int64]models.ChainBlock) {
				setNativeObservationReferenceCheckpoint(t, fixture, blocks, 2, 1, false, false)
			},
		},
		{
			name: "safe", mode: models.ConfirmationPolicyModeSafeTag,
			target: pointerToConfirmationPhase(models.ConfirmationPhaseSafe),
			initialSet: func(t *testing.T, fixture nativeObservationFixture, blocks map[int64]models.ChainBlock) {
				setNativeObservationReferenceCheckpoint(t, fixture, blocks, 3, 2, true, false)
			},
			regress: func(t *testing.T, fixture nativeObservationFixture, blocks map[int64]models.ChainBlock) {
				setNativeObservationReferenceCheckpoint(t, fixture, blocks, 3, 1, true, false)
			},
		},
		{
			name: "finalized", mode: models.ConfirmationPolicyModeFinalizedTag,
			target: pointerToConfirmationPhase(models.ConfirmationPhaseFinalized),
			initialSet: func(t *testing.T, fixture nativeObservationFixture, blocks map[int64]models.ChainBlock) {
				setNativeObservationReferenceCheckpoint(t, fixture, blocks, 3, 2, true, true)
			},
			regress: func(t *testing.T, fixture nativeObservationFixture, blocks map[int64]models.ChainBlock) {
				setNativeObservationReferenceCheckpoint(t, fixture, blocks, 3, 1, true, true)
			},
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := newNativeObservationFixture(t, "1")
			blocks := seedNativeObservationReferenceBlocks(
				t, fixture, 3, 2, models.ChainFinalityProvisional,
			)
			testCase.initialSet(t, fixture, blocks)
			activateNativeObservationReferencePolicy(
				t, fixture, testCase.mode, testCase.required, testCase.target,
			)
			node := &fakeNativeBalanceNode{
				chainID: big.NewInt(8453), balance: big.NewInt(1_000_000_000_000_000_000),
				wantHash: common.HexToHash(*blocks[2].BlockHash),
				beforeBalance: func() {
					testCase.regress(t, fixture, blocks)
				},
			}
			_, _, err := fixture.store.ObserveNativeBalance(
				context.Background(), fixture.item.ID,
				nativeObservationNetwork(t, fixture, "regressed-reference-rpc", node),
			)
			if !errors.Is(err, evmsweep.ErrCheckpointUnavailable) {
				t.Fatalf("regressed %s reference error = %v", testCase.name, err)
			}
			var count int64
			if dbErr := fixture.db.Model(&models.EVMSweepBalanceObservation{}).
				Count(&count).Error; dbErr != nil || count != 0 {
				t.Fatalf("regressed %s reference evidence = %d, %v", testCase.name, count, dbErr)
			}
		})
	}
}

func TestEVMSweepNativeBalanceObservationRejectsZeroTagHashBeforeRPC(t *testing.T) {
	zeroHash := "0x" + strings.Repeat("0", 64)
	for _, testCase := range []struct {
		name   string
		mode   models.ConfirmationPolicyMode
		target models.ConfirmationPhase
		column string
	}{
		{
			name: "safe", mode: models.ConfirmationPolicyModeSafeTag,
			target: models.ConfirmationPhaseSafe, column: "safe_hash",
		},
		{
			name: "finalized", mode: models.ConfirmationPolicyModeFinalizedTag,
			target: models.ConfirmationPhaseFinalized, column: "finalized_hash",
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := newNativeObservationFixture(t, "1")
			blocks := seedNativeObservationReferenceBlocks(
				t, fixture, 3, 2, models.ChainFinalityProvisional,
			)
			setNativeObservationReferenceCheckpoint(t, fixture, blocks, 3, 2, true, true)
			activateNativeObservationReferencePolicy(
				t, fixture, testCase.mode, nil, &testCase.target,
			)
			if result := fixture.db.Model(&models.ChainSyncCheckpoint{}).
				Where("id = ?", fixture.checkpoint.ID).
				Update(testCase.column, zeroHash); result.Error != nil || result.RowsAffected != 1 {
				t.Fatalf("set zero %s: rows=%d err=%v", testCase.column, result.RowsAffected, result.Error)
			}
			node := &fakeNativeBalanceNode{
				chainID: big.NewInt(8453), balance: big.NewInt(1_000_000_000_000_000_000),
			}
			_, _, err := fixture.store.ObserveNativeBalance(
				context.Background(), fixture.item.ID,
				nativeObservationNetwork(t, fixture, "zero-tag-rpc", node),
			)
			if !errors.Is(err, evmsweep.ErrCheckpointUnavailable) ||
				node.chainCalls != 0 || node.balanceCalls != 0 {
				t.Fatalf("zero %s = chain:%d balance:%d err:%v",
					testCase.column, node.chainCalls, node.balanceCalls, err)
			}
		})
	}
}

func seedNativeObservationReferenceBlocks(
	t *testing.T,
	fixture nativeObservationFixture,
	lastPosition int64,
	referencePosition int64,
	referenceFinality models.ChainFinality,
) map[int64]models.ChainBlock {
	t.Helper()
	blocks := map[int64]models.ChainBlock{fixture.block.Position: fixture.block}
	parentHash := *fixture.block.BlockHash
	for position := fixture.block.Position + 1; position <= lastPosition; position++ {
		hash := fmt.Sprintf("0x%064x", position+100)
		finality := models.ChainFinalityConfirmed
		if position == referencePosition {
			finality = referenceFinality
		} else if referenceFinality == models.ChainFinalityFinalized && position < referencePosition {
			finality = models.ChainFinalityFinalized
		}
		now := time.Now().UTC().Truncate(time.Microsecond)
		block := models.ChainBlock{
			ID: uuid.New(), BlockchainID: fixture.asset.BlockchainID, Position: position,
			BlockHash: &hash, ParentHash: &parentHash,
			Status: models.ChainBlockStatusCanonical, Finality: finality,
			Metadata:  datatypes.JSON([]byte(`{"native_observation_reference":true}`)),
			CreatedAt: now, UpdatedAt: now,
		}
		if err := fixture.db.Omit(clause.Associations).Create(&block).Error; err != nil {
			t.Fatalf("create native observation reference block %d: %v", position, err)
		}
		blocks[position] = block
		parentHash = hash
	}
	return blocks
}

func pointerToInt64(value int64) *int64 { return &value }

func pointerToConfirmationPhase(value models.ConfirmationPhase) *models.ConfirmationPhase {
	return &value
}

func setNativeObservationReferenceCheckpoint(
	t *testing.T,
	fixture nativeObservationFixture,
	blocks map[int64]models.ChainBlock,
	lastPosition int64,
	referencePosition int64,
	withSafeHead bool,
	withFinalizedHead bool,
) {
	t.Helper()
	last, reference := blocks[lastPosition], blocks[referencePosition]
	now := time.Now().UTC().Truncate(time.Microsecond)
	updates := map[string]any{
		"version":                 gorm.Expr("version + 1"),
		"next_position":           last.Position + 1,
		"last_block_id":           last.ID,
		"last_block_hash":         *last.BlockHash,
		"observed_position":       last.Position,
		"observed_hash":           *last.BlockHash,
		"safe_position":           nil,
		"safe_hash":               nil,
		"finalized_position":      nil,
		"finalized_hash":          nil,
		"node_heads_observed_at":  now,
		"last_successful_scan_at": now,
		"scanner_stale":           false,
		"scanner_lag":             int64(0),
		"updated_at":              now,
	}
	if withSafeHead {
		updates["safe_position"] = reference.Position
		updates["safe_hash"] = *reference.BlockHash
	}
	if withFinalizedHead {
		updates["finalized_position"] = reference.Position
		updates["finalized_hash"] = *reference.BlockHash
	}
	result := fixture.db.Model(&models.ChainSyncCheckpoint{}).
		Where("id = ?", fixture.checkpoint.ID).Updates(updates)
	if result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("set native observation reference checkpoint: rows=%d err=%v",
			result.RowsAffected, result.Error)
	}
}

func activateNativeObservationReferencePolicy(
	t *testing.T,
	fixture nativeObservationFixture,
	mode models.ConfirmationPolicyMode,
	required *int64,
	target *models.ConfirmationPhase,
) uuid.UUID {
	t.Helper()
	policyID := uuid.New()
	createConfirmationPolicy(
		t, fixture.db, policyID, fixture.asset.BlockchainID, 1, mode, required, target,
	)
	result := fixture.db.Model(&models.ConfirmationPolicyHead{}).
		Where("blockchain_id = ?", fixture.asset.BlockchainID).
		Updates(map[string]any{
			"policy_id":         policyID,
			"policy_version":    int64(1),
			"activated_by":      "native-observation-reference-test",
			"activation_reason": "reference-selection acceptance",
			"activated_at":      gorm.Expr("clock_timestamp()"),
			"updated_at":        gorm.Expr("clock_timestamp()"),
		})
	if result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("activate native observation reference policy: rows=%d err=%v",
			result.RowsAffected, result.Error)
	}
	return policyID
}
