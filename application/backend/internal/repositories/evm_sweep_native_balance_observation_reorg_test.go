package repositories_test

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/canonical"
	chainevm "fiatless/internal/chainsync/evm"
	"fiatless/internal/chainsync/scan"
	"fiatless/internal/evmsweep"
	"fiatless/internal/models"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type nativeObservationReorgSource struct {
	heads   scan.Heads
	headers map[uint64]scan.BlockHeader
}

func (source *nativeObservationReorgSource) Heads(context.Context) (scan.Heads, error) {
	return source.heads, nil
}

func (source *nativeObservationReorgSource) Header(
	_ context.Context,
	position uint64,
) (scan.BlockHeader, error) {
	header, ok := source.headers[position]
	if !ok {
		return scan.BlockHeader{}, errors.New("missing native observation reorg header")
	}
	return header, nil
}

func (*nativeObservationReorgSource) Block(context.Context, uint64) (scan.BlockEnvelope[chainevm.Observation], error) {
	return scan.BlockEnvelope[chainevm.Observation]{}, errors.New("native observation reorg must not fetch a block body")
}

func TestEVMSweepNativeBalanceObservationRejectsCanonicalReorgDuringRPCGap(t *testing.T) {
	t.Parallel()
	fixture := newNativeObservationFixture(t, "1")
	now := time.Now().UTC().Truncate(time.Microsecond)
	oldAnchorHash := *fixture.block.BlockHash
	oldTipHash := "0x" + strings.Repeat("2", 64)
	newTipHash := "0x" + strings.Repeat("3", 64)
	tipPosition := fixture.block.Position + 1
	tip := models.ChainBlock{
		ID: uuid.New(), BlockchainID: fixture.asset.BlockchainID, Position: tipPosition,
		BlockHash: &oldTipHash, ParentHash: &oldAnchorHash, BlockTime: &now,
		Status: models.ChainBlockStatusCanonical, Finality: models.ChainFinalityConfirmed,
		Metadata:  datatypes.JSON([]byte(`{"native_observation_reorg":true}`)),
		CreatedAt: now, UpdatedAt: now,
	}
	if err := fixture.db.Omit(clause.Associations).Create(&tip).Error; err != nil {
		t.Fatalf("create native observation reorg tip: %v", err)
	}

	required, current, remaining := int64(1), int64(0), int64(1)
	progress, lag := int16(0), int64(0)
	transaction := models.ChainTransaction{
		ID: uuid.New(), BlockchainID: fixture.asset.BlockchainID,
		TxHash: "0x" + strings.Repeat("4", 64), InclusionBlockID: &tip.ID,
		InclusionPosition: &tipPosition, InclusionBlockHash: &oldTipHash,
		State:             models.ChainTransactionStateDetected,
		EffectivePolicyID: fixture.policyID, EffectivePolicyVersion: 1,
		ConfirmationMode:          models.ConfirmationPolicyModeCount,
		RequiredConfirmationCount: &required, CurrentConfirmationCount: &current,
		RemainingConfirmationCount: &remaining, ProgressPercent: &progress,
		RequiredPosition: &tipPosition, ConfirmationCalculatedAt: now,
		ScannerStale: false, ScannerLag: &lag,
		Metadata: datatypes.JSON([]byte(`{}`)), CreatedAt: now, UpdatedAt: now,
	}
	if err := fixture.db.Omit(clause.Associations).Create(&transaction).Error; err != nil {
		t.Fatalf("create native observation reorg transaction: %v", err)
	}
	event := models.ChainEvent{
		ID: uuid.New(), BlockchainID: fixture.asset.BlockchainID,
		ChainTransactionID: &transaction.ID, BlockID: &tip.ID,
		BlockPosition: &tipPosition, BlockHash: &oldTipHash,
		EventKey: "native-observation-reorg:" + transaction.TxHash, TxID: transaction.TxHash,
		EventKind: "evm_native_transfer", Source: models.ChainEventSourceNode,
		Status: models.ChainEventStatusCanonical, Finality: models.ChainFinalityProvisional,
		AllowlistRevision: 1, Metadata: datatypes.JSON([]byte(`{}`)),
		CreatedAt: now, UpdatedAt: now,
	}
	if err := fixture.db.Omit(clause.Associations).Create(&event).Error; err != nil {
		t.Fatalf("create native observation reorg event: %v", err)
	}
	result := fixture.db.Model(&models.ChainSyncCheckpoint{}).
		Where("id = ?", fixture.checkpoint.ID).
		Updates(map[string]any{
			"next_position": tipPosition + 1, "last_block_id": tip.ID,
			"last_block_hash": oldTipHash, "version": gorm.Expr("version + 1"),
			"observed_position": tipPosition, "observed_hash": oldTipHash,
			"scanner_stale": false, "scanner_lag": int64(0), "last_error": nil,
			"node_heads_observed_at": now, "last_successful_scan_at": now, "updated_at": now,
		})
	if result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("advance native observation checkpoint to reorg tip: rows=%d err=%v", result.RowsAffected, result.Error)
	}

	decoder, err := chainevm.NewDecoder(chainevm.Asset{
		ChainAssetID: fixture.asset.NativeAssetID, Decimals: 18,
	}, nil)
	if err != nil {
		t.Fatalf("construct native observation reorg decoder: %v", err)
	}
	writer, err := canonical.NewWriter(
		fixture.db,
		canonical.WithAddressMode(fixture.asset.BlockchainID, canonical.AddressCaseInsensitive),
	)
	if err != nil {
		t.Fatalf("construct native observation reorg writer: %v", err)
	}
	source := &nativeObservationReorgSource{
		heads: scan.Heads{
			Observed:   scan.Head{Position: uint64(tipPosition), Hash: newTipHash},
			ObservedAt: now,
		},
		headers: map[uint64]scan.BlockHeader{
			uint64(fixture.block.Position): {
				Position: uint64(fixture.block.Position), Hash: oldAnchorHash, BlockTime: now,
			},
		},
	}
	scanner, err := scan.NewScanner[chainevm.Observation](fixture.db, scan.Envelopes[chainevm.Observation](source), decoder, writer, scan.Config{
		Stream:       chainevm.Stream,
		BlockchainID: fixture.asset.BlockchainID, AllowlistRevision: 1,
		Owner: "native-observation-reorg-scanner", Provider: "test-rpc",
		LeaseDuration: time.Minute, MaxReorgDepth: 8,
	})
	if err != nil {
		t.Fatalf("construct native observation reorg scanner: %v", err)
	}

	node := &fakeNativeBalanceNode{
		chainID: big.NewInt(8453), balance: big.NewInt(1_000_000_000_000_000_000),
		wantHash: common.HexToHash(oldTipHash),
		beforeBalance: func() {
			rewound, runErr := scanner.RunOnce(t.Context())
			if runErr != nil {
				t.Fatalf("rewind canonical chain during native balance RPC: %v", runErr)
			}
			if rewound.Outcome != scan.OutcomeRewound || rewound.ReorgDepth != 1 ||
				rewound.NextPosition != fixture.block.Position+1 {
				t.Fatalf("native observation reorg result = %#v", rewound)
			}
		},
	}

	_, _, err = fixture.store.ObserveNativeBalance(
		t.Context(), fixture.item.ID,
		nativeObservationNetwork(t, fixture, "primary-rpc", node),
	)
	if !errors.Is(err, evmsweep.ErrCheckpointUnavailable) &&
		!errors.Is(err, evmsweep.ErrNativeObservationStale) {
		t.Fatalf("observation across canonical reorg error = %T %v", err, err)
	}
	var evidenceCount int64
	if dbErr := fixture.db.Model(&models.EVMSweepBalanceObservation{}).
		Where("evm_sweep_item_id = ?", fixture.item.ID).Count(&evidenceCount).Error; dbErr != nil || evidenceCount != 0 {
		t.Fatalf("observation evidence after canonical reorg = %d, %v", evidenceCount, dbErr)
	}

	var reorgTip models.ChainBlock
	if err := fixture.db.First(&reorgTip, "id = ?", tip.ID).Error; err != nil ||
		reorgTip.Status != models.ChainBlockStatusOrphaned {
		t.Fatalf("reorg tip = %+v, %v", reorgTip, err)
	}
	var reorgTransaction models.ChainTransaction
	if err := fixture.db.First(&reorgTransaction, "id = ?", transaction.ID).Error; err != nil ||
		reorgTransaction.State != models.ChainTransactionStateReverted ||
		reorgTransaction.InclusionBlockID != nil {
		t.Fatalf("reorg transaction = %+v, %v", reorgTransaction, err)
	}
	var reorgEvent models.ChainEvent
	if err := fixture.db.First(&reorgEvent, "id = ?", event.ID).Error; err != nil ||
		reorgEvent.Status != models.ChainEventStatusOrphaned {
		t.Fatalf("reorg event = %+v, %v", reorgEvent, err)
	}
	var checkpoint models.ChainSyncCheckpoint
	if err := fixture.db.First(&checkpoint, "id = ?", fixture.checkpoint.ID).Error; err != nil ||
		checkpoint.NextPosition != fixture.block.Position+1 || checkpoint.LastBlockID == nil ||
		*checkpoint.LastBlockID != fixture.block.ID || checkpoint.LastBlockHash == nil ||
		*checkpoint.LastBlockHash != oldAnchorHash || checkpoint.ScannerLag == nil ||
		*checkpoint.ScannerLag != 1 {
		t.Fatalf("checkpoint after native observation reorg = %+v, %v", checkpoint, err)
	}
}
