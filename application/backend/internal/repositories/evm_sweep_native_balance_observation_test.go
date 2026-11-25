package repositories_test

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/evmsweep"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type nativeObservationFixture struct {
	db           *gorm.DB
	asset        outboundAssetFixture
	store        *evmsweep.Store
	item         models.EVMSweepItem
	wallet       models.DepositWallet
	checkpoint   models.ChainSyncCheckpoint
	block        models.ChainBlock
	policyID     uuid.UUID
	confirmedRaw string
}

type fakeNativeBalanceNode struct {
	chainID       *big.Int
	balance       *big.Int
	chainErr      error
	balanceErr    error
	wantHash      common.Hash
	account       common.Address
	chainCalls    int
	balanceCalls  int
	beforeBalance func()
}

func (node *fakeNativeBalanceNode) ChainID(context.Context) (*big.Int, error) {
	node.chainCalls++
	if node.chainErr != nil {
		return nil, node.chainErr
	}
	if node.chainID == nil {
		return nil, nil
	}
	return new(big.Int).Set(node.chainID), nil
}

func (node *fakeNativeBalanceNode) BalanceAtCanonicalHash(
	_ context.Context,
	account common.Address,
	hash common.Hash,
) (*big.Int, error) {
	node.balanceCalls++
	node.account = account
	if node.beforeBalance != nil {
		node.beforeBalance()
	}
	if node.wantHash != (common.Hash{}) && hash != node.wantHash {
		return nil, errors.New("unexpected canonical block hash")
	}
	if node.balanceErr != nil {
		return nil, node.balanceErr
	}
	if node.balance == nil {
		return nil, nil
	}
	return new(big.Int).Set(node.balance), nil
}

func nativeObservationNetwork(
	t *testing.T,
	fixture nativeObservationFixture,
	provider string,
	node evmsweep.NativeBalanceRPC,
) evmsweep.NativeObservationNetwork {
	t.Helper()
	network, err := evmsweep.NewNativeObservationNetwork(
		fixture.asset.BlockchainID, 8453, provider, node,
	)
	if err != nil {
		t.Fatalf("create native observation network: %v", err)
	}
	return network
}

func TestEVMSweepNativeBalanceObservationPersistsBothCeilingsAndReplays(t *testing.T) {
	t.Parallel()
	fixture := newNativeObservationFixture(t, "1.5")
	nodeBalance, _ := new(big.Int).SetString("1200000000000000000", 10)
	node := &fakeNativeBalanceNode{
		chainID: big.NewInt(8453), balance: nodeBalance,
		wantHash: common.HexToHash(*fixture.block.BlockHash),
	}

	observed, replayed, err := fixture.store.ObserveNativeBalance(
		context.Background(), fixture.item.ID,
		nativeObservationNetwork(t, fixture, "primary-rpc", node),
	)
	if err != nil || replayed {
		t.Fatalf("first native observation = replayed:%t err:%v", replayed, err)
	}
	confirmed, _ := new(big.Int).SetString(fixture.confirmedRaw, 10)
	if observed.EVMSweepItemID != fixture.item.ID || observed.BlockchainID != fixture.asset.BlockchainID ||
		observed.CheckpointID != fixture.checkpoint.ID || observed.CheckpointVersion != fixture.checkpoint.Version ||
		observed.ConfirmationPolicyID != fixture.policyID || observed.ConfirmationPolicyVersion != 1 ||
		observed.BlockID != fixture.block.ID || observed.BlockPosition != fixture.block.Position ||
		observed.BlockHash != strings.ToLower(*fixture.block.BlockHash) ||
		observed.SourceAddress != strings.ToLower(*fixture.wallet.Address) ||
		(observed.EIP155ChainID == nil || *observed.EIP155ChainID != 8453) ||
		observed.Provider != "primary-rpc" || observed.ObservedAt.IsZero() ||
		observed.ConfirmedEffectsBalanceAtomic.Coefficient().Cmp(confirmed) != 0 ||
		observed.NodeBalanceAtomic.Coefficient().Cmp(nodeBalance) != 0 {
		t.Fatalf("native observation = %+v", observed)
	}
	if node.chainCalls != 1 || node.balanceCalls != 1 {
		t.Fatalf("first node calls = chain:%d balance:%d", node.chainCalls, node.balanceCalls)
	}
	if node.account != common.HexToAddress(*fixture.wallet.Address) {
		t.Fatalf("observed RPC account = %s, want %s", node.account, *fixture.wallet.Address)
	}

	if result := fixture.db.Model(&models.ChainSyncCheckpoint{}).
		Where("id = ?", fixture.checkpoint.ID).
		Updates(map[string]any{"version": gorm.Expr("version + 1"), "updated_at": time.Now().UTC()}); result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("advance checkpoint before replay: rows=%d err=%v", result.RowsAffected, result.Error)
	}
	replayedObservation, replayed, err := fixture.store.ObserveNativeBalance(
		context.Background(), fixture.item.ID,
		nativeObservationNetwork(t, fixture, "backup-rpc", node),
	)
	if err != nil || !replayed || replayedObservation.ID != observed.ID ||
		replayedObservation.Provider != "primary-rpc" ||
		replayedObservation.CheckpointVersion != fixture.checkpoint.Version {
		t.Fatalf("replayed native observation = id:%s replayed:%t err:%v", replayedObservation.ID, replayed, err)
	}
	var count int64
	if err := fixture.db.Model(&models.EVMSweepBalanceObservation{}).
		Where("evm_sweep_item_id = ?", fixture.item.ID).Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("observation count = %d, %v", count, err)
	}
	if node.chainCalls != 2 || node.balanceCalls != 2 {
		t.Fatalf("replay node calls = chain:%d balance:%d", node.chainCalls, node.balanceCalls)
	}
}

func TestEVMSweepNativeBalanceObservationAcceptsHealthyCheckpointAdvance(t *testing.T) {
	t.Parallel()
	fixture := newNativeObservationFixture(t, "1")
	position := fixture.block.Position + 1
	hash := "0x" + strings.Repeat("2", 64)
	parentHash := *fixture.block.BlockHash
	node := &fakeNativeBalanceNode{
		chainID: big.NewInt(8453), balance: big.NewInt(1_000_000_000_000_000_000),
		wantHash: common.HexToHash(*fixture.block.BlockHash),
		beforeBalance: func() {
			now := time.Now().UTC().Truncate(time.Microsecond)
			block := models.ChainBlock{
				ID: uuid.New(), BlockchainID: fixture.asset.BlockchainID, Position: position,
				BlockHash: &hash, ParentHash: &parentHash,
				Status: models.ChainBlockStatusCanonical, Finality: models.ChainFinalityConfirmed,
				Metadata: datatypes.JSON([]byte(`{}`)), CreatedAt: now, UpdatedAt: now,
			}
			if err := fixture.db.Omit(clause.Associations).Create(&block).Error; err != nil {
				t.Fatalf("create advanced checkpoint block: %v", err)
			}
			result := fixture.db.Model(&models.ChainSyncCheckpoint{}).
				Where("id = ?", fixture.checkpoint.ID).
				Updates(map[string]any{
					"version": gorm.Expr("version + 1"), "next_position": position + 1,
					"last_block_id": block.ID, "last_block_hash": hash,
					"observed_position": position, "observed_hash": hash, "updated_at": now,
				})
			if result.Error != nil || result.RowsAffected != 1 {
				t.Fatalf("advance checkpoint: rows=%d err=%v", result.RowsAffected, result.Error)
			}
		},
	}

	observed, replayed, err := fixture.store.ObserveNativeBalance(
		context.Background(), fixture.item.ID,
		nativeObservationNetwork(t, fixture, "primary-rpc", node),
	)
	if err != nil || replayed || observed.CheckpointVersion != fixture.checkpoint.Version ||
		observed.BlockID != fixture.block.ID || observed.BlockPosition != fixture.block.Position ||
		observed.BlockHash != strings.ToLower(*fixture.block.BlockHash) {
		t.Fatalf("observation across checkpoint advance = %+v replayed:%t err:%v", observed, replayed, err)
	}
}

func TestEVMSweepNativeBalanceObservationRejectsIdentityAndRPCFailuresWithoutEvidence(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		node func(nativeObservationFixture) *fakeNativeBalanceNode
		want error
	}{
		{
			name: "wrong chain",
			node: func(fixture nativeObservationFixture) *fakeNativeBalanceNode {
				return &fakeNativeBalanceNode{chainID: big.NewInt(1), balance: big.NewInt(1),
					wantHash: common.HexToHash(*fixture.block.BlockHash)}
			},
			want: evmsweep.ErrNativeObservationNode,
		},
		{
			name: "provider failure",
			node: func(fixture nativeObservationFixture) *fakeNativeBalanceNode {
				return &fakeNativeBalanceNode{chainID: big.NewInt(8453),
					balanceErr: errors.New("provider-secret"),
					wantHash:   common.HexToHash(*fixture.block.BlockHash)}
			},
		},
		{
			name: "null balance",
			node: func(fixture nativeObservationFixture) *fakeNativeBalanceNode {
				return &fakeNativeBalanceNode{chainID: big.NewInt(8453),
					wantHash: common.HexToHash(*fixture.block.BlockHash)}
			},
			want: evmsweep.ErrNativeObservationNode,
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := newNativeObservationFixture(t, "1")
			_, _, err := fixture.store.ObserveNativeBalance(
				context.Background(), fixture.item.ID,
				nativeObservationNetwork(t, fixture, "primary-rpc", testCase.node(fixture)),
			)
			if testCase.want != nil && !errors.Is(err, testCase.want) {
				t.Fatalf("error = %T %v, want %v", err, err, testCase.want)
			}
			if testCase.want == nil {
				var rpcErr *evmsweep.NativeObservationRPCError
				if !errors.As(err, &rpcErr) || strings.Contains(err.Error(), "provider-secret") {
					t.Fatalf("provider error = %T %v", err, err)
				}
			}
			var count int64
			if dbErr := fixture.db.Model(&models.EVMSweepBalanceObservation{}).Count(&count).Error; dbErr != nil || count != 0 {
				t.Fatalf("failed observation count = %d, %v", count, dbErr)
			}
		})
	}
}

func TestEVMSweepNativeBalanceObservationRejectsCheckpointFenceDuringRPC(t *testing.T) {
	t.Parallel()
	fixture := newNativeObservationFixture(t, "1")
	node := &fakeNativeBalanceNode{
		chainID: big.NewInt(8453), balance: big.NewInt(1_000_000_000_000_000_000),
		wantHash: common.HexToHash(*fixture.block.BlockHash),
		beforeBalance: func() {
			result := fixture.db.Model(&models.ChainSyncCheckpoint{}).
				Where("id = ?", fixture.checkpoint.ID).
				Updates(map[string]any{
					"version": gorm.Expr("version + 1"), "scanner_stale": true,
					"updated_at": time.Now().UTC(),
				})
			if result.Error != nil || result.RowsAffected != 1 {
				t.Fatalf("fence checkpoint: rows=%d err=%v", result.RowsAffected, result.Error)
			}
		},
	}

	_, _, err := fixture.store.ObserveNativeBalance(
		context.Background(), fixture.item.ID,
		nativeObservationNetwork(t, fixture, "primary-rpc", node),
	)
	if !errors.Is(err, evmsweep.ErrCheckpointUnavailable) {
		t.Fatalf("checkpoint-fenced observation error = %v", err)
	}
	var count int64
	if dbErr := fixture.db.Model(&models.EVMSweepBalanceObservation{}).Count(&count).Error; dbErr != nil || count != 0 {
		t.Fatalf("checkpoint-fenced observation count = %d, %v", count, dbErr)
	}
}

func TestEVMSweepNativeBalanceObservationFailsClosedOnNegativeProjection(t *testing.T) {
	t.Parallel()
	fixture := newNativeObservationFixture(t, "-0.1")
	node := &fakeNativeBalanceNode{chainID: big.NewInt(8453), balance: big.NewInt(1)}

	_, _, err := fixture.store.ObserveNativeBalance(
		context.Background(), fixture.item.ID,
		nativeObservationNetwork(t, fixture, "primary-rpc", node),
	)
	if !errors.Is(err, evmsweep.ErrNativeBalanceProjection) {
		t.Fatalf("negative projection error = %v", err)
	}
	if node.chainCalls != 0 || node.balanceCalls != 0 {
		t.Fatalf("negative projection reached node: chain=%d balance=%d", node.chainCalls, node.balanceCalls)
	}
}

func TestEVMSweepNativeBalanceObservationIncludesConfirmedHistoryAndFees(t *testing.T) {
	t.Parallel()
	fixture := newNativeObservationFixture(t, "1")
	seedConfirmedNativeObservationEffect(
		t, fixture.db, fixture.asset, fixture.wallet, fixture.block, fixture.policyID,
		"0.25", models.ChainEventSourceIndexer, models.ChainEffectKindBalanceDelta, false,
	)
	seedConfirmedNativeObservationEffect(
		t, fixture.db, fixture.asset, fixture.wallet, fixture.block, fixture.policyID,
		"-0.1", models.ChainEventSourceIndexer, models.ChainEffectKindFee, false,
	)
	want := big.NewInt(1_150_000_000_000_000_000)
	node := &fakeNativeBalanceNode{
		chainID: big.NewInt(8453), balance: want,
		wantHash: common.HexToHash(*fixture.block.BlockHash),
	}

	observed, replayed, err := fixture.store.ObserveNativeBalance(
		context.Background(), fixture.item.ID,
		nativeObservationNetwork(t, fixture, "primary-rpc", node),
	)
	if err != nil || replayed ||
		observed.ConfirmedEffectsBalanceAtomic.Coefficient().Cmp(want) != 0 {
		t.Fatalf("history-aware native observation = %+v replayed:%t err:%v", observed, replayed, err)
	}
	var blocklessConfirmed int64
	if err := fixture.db.Model(&models.ChainEvent{}).
		Where("source = 'indexer' AND status = 'canonical' AND finality = 'confirmed' AND block_id IS NULL").
		Count(&blocklessConfirmed).Error; err != nil || blocklessConfirmed != 2 {
		t.Fatalf("confirmed blockless history events = %d, %v", blocklessConfirmed, err)
	}
}

func TestEVMSweepNativeBalanceObservationRejectsEffectMutationDuringRPC(t *testing.T) {
	t.Parallel()
	fixture := newNativeObservationFixture(t, "1")
	node := &fakeNativeBalanceNode{
		chainID: big.NewInt(8453), balance: big.NewInt(1_100_000_000_000_000_000),
		wantHash: common.HexToHash(*fixture.block.BlockHash),
		beforeBalance: func() {
			seedNativeObservationEffect(
				t, fixture.db, fixture.asset, fixture.wallet, fixture.block, fixture.policyID, "0.1",
			)
		},
	}

	_, _, err := fixture.store.ObserveNativeBalance(
		context.Background(), fixture.item.ID,
		nativeObservationNetwork(t, fixture, "primary-rpc", node),
	)
	// The block is still canonical: back-pressure, so the lane observes again uncharged.
	if !errors.Is(err, evmsweep.ErrCheckpointUnavailable) {
		t.Fatalf("effect-mutated observation error = %v", err)
	}
	var count int64
	if dbErr := fixture.db.Model(&models.EVMSweepBalanceObservation{}).Count(&count).Error; dbErr != nil || count != 0 {
		t.Fatalf("effect-mutated observation count = %d, %v", count, dbErr)
	}
}

func newNativeObservationFixture(t *testing.T, confirmedAmount string) nativeObservationFixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	asset := seedOutboundAssetFixture(t, db)
	wallet := newSweepDepositWallet(t, db, asset)
	ensureSweepFixtureEnabled(t, db, asset)
	store, err := evmsweep.NewStore(db, sweepPolicySet(t, asset))
	if err != nil {
		t.Fatal(err)
	}
	session, err := store.QueueSession(context.Background(), evmsweep.QueueSessionRequest{
		BlockchainID: asset.BlockchainID,
		ChainAssetID: asset.NativeAssetID, RequestToken: uuid.New(), CreatedBy: "native-observation-test",
	})
	if err != nil {
		t.Fatalf("queue native observation session: %v", err)
	}
	lease, err := store.ClaimPlanningForNetworks(
		context.Background(), "native-observation-planner", time.Minute, []uuid.UUID{asset.BlockchainID},
	)
	if err != nil {
		t.Fatalf("claim native observation plan: %v", err)
	}
	page, err := store.AdvancePlanningPage(context.Background(), *lease, 10)
	if err != nil || !page.Completed || page.Enrolled != 1 {
		t.Fatalf("plan native observation item = %+v, %v", page, err)
	}
	var item models.EVMSweepItem
	if err := db.Where("session_id = ? AND status = 'queued'", session.ID).Take(&item).Error; err != nil {
		t.Fatalf("load planned native item: %v", err)
	}

	var checkpoint models.ChainSyncCheckpoint
	if err := db.Where("blockchain_id = ? AND stream = ?", asset.BlockchainID, "live:evm:canonical:v1").
		Take(&checkpoint).Error; err != nil {
		t.Fatalf("load native observation checkpoint: %v", err)
	}
	var block models.ChainBlock
	if checkpoint.LastBlockID == nil || db.Where("id = ?", checkpoint.LastBlockID).Take(&block).Error != nil {
		t.Fatal("load native observation block")
	}
	policyID := seedNativeObservationPolicy(t, db, asset.BlockchainID)
	confirmedRaw := seedNativeObservationEffect(
		t, db, asset, wallet, block, policyID, confirmedAmount,
	)
	return nativeObservationFixture{
		db: db, asset: asset, store: store, item: item, wallet: wallet,
		checkpoint: checkpoint, block: block, policyID: policyID, confirmedRaw: confirmedRaw,
	}
}

func seedNativeObservationPolicy(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) uuid.UUID {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Microsecond)
	required := int64(1)
	policy := models.ConfirmationPolicy{
		ID: uuid.New(), BlockchainID: blockchainID, Version: 1,
		Mode: models.ConfirmationPolicyModeCount, RequiredConfirmationCount: &required,
		CreatedBy: "native-observation-test", ChangeReason: "one confirmation test policy",
		ActivatedAt: now, CreatedAt: now,
	}
	if err := db.Omit(clause.Associations).Create(&policy).Error; err != nil {
		t.Fatalf("create native observation policy: %v", err)
	}
	head := models.ConfirmationPolicyHead{
		BlockchainID: blockchainID, PolicyID: policy.ID, PolicyVersion: 1,
		ActivatedBy: "native-observation-test", ActivationReason: "test policy",
		ActivatedAt: now, CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Omit(clause.Associations).Create(&head).Error; err != nil {
		t.Fatalf("create native observation policy head: %v", err)
	}
	return policy.ID
}

func seedNativeObservationEffect(
	t *testing.T,
	db *gorm.DB,
	asset outboundAssetFixture,
	wallet models.DepositWallet,
	block models.ChainBlock,
	policyID uuid.UUID,
	amount string,
) string {
	return seedConfirmedNativeObservationEffect(
		t, db, asset, wallet, block, policyID, amount,
		models.ChainEventSourceNode, models.ChainEffectKindBalanceDelta, true,
	)
}

func seedConfirmedNativeObservationEffect(
	t *testing.T,
	db *gorm.DB,
	asset outboundAssetFixture,
	wallet models.DepositWallet,
	block models.ChainBlock,
	policyID uuid.UUID,
	amount string,
	source models.ChainEventSource,
	kind models.ChainEffectKind,
	anchored bool,
) string {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Microsecond)
	required, current, remaining := int64(1), int64(1), int64(0)
	progress := int16(100)
	position := block.Position
	confirmedAt := now
	succeeded := true
	lag := int64(0)
	var blockID *uuid.UUID
	if anchored {
		blockID = &block.ID
	}
	txHash := "0x" + strings.ReplaceAll(uuid.NewString(), "-", "") + strings.Repeat("0", 32)
	transaction := models.ChainTransaction{
		ID: uuid.New(), BlockchainID: asset.BlockchainID, TxHash: txHash,
		InclusionBlockID: blockID, InclusionPosition: &position, InclusionBlockHash: block.BlockHash,
		State: models.ChainTransactionStateConfirmed, Succeeded: &succeeded,
		EffectivePolicyID: policyID, EffectivePolicyVersion: 1,
		ConfirmationMode:          models.ConfirmationPolicyModeCount,
		RequiredConfirmationCount: &required, CurrentConfirmationCount: &current,
		RemainingConfirmationCount: &remaining, ProgressPercent: &progress,
		RequiredPosition: &position, ProcessedPosition: &position,
		ConfirmationCalculatedAt: now, ScannerStale: false, ScannerLag: &lag,
		ConfirmedAt: &confirmedAt, Metadata: datatypes.JSON([]byte(`{}`)),
		CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Omit(clause.Associations).Create(&transaction).Error; err != nil {
		t.Fatalf("create native observation transaction: %v", err)
	}
	event := models.ChainEvent{
		ID: uuid.New(), BlockchainID: asset.BlockchainID,
		ChainTransactionID: &transaction.ID, BlockID: blockID,
		BlockPosition: &position, BlockHash: block.BlockHash,
		EventKey: "native-observation:" + uuid.NewString(), TxID: txHash,
		EventKind: "evm_native_transfer", Source: source,
		Status: models.ChainEventStatusCanonical, Finality: models.ChainFinalityConfirmed,
		AllowlistRevision: 1, Metadata: datatypes.JSON([]byte(`{}`)),
		CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Omit(clause.Associations).Create(&event).Error; err != nil {
		t.Fatalf("create native observation event: %v", err)
	}
	exact := testutil.MustParseExactAmount(amount)
	rawAtomic, err := exact.AtomicUnits(18)
	if err != nil {
		t.Fatalf("native observation atomic amount: %v", err)
	}
	effect := models.ChainEffect{
		ID: uuid.New(), BlockchainID: asset.BlockchainID, EventID: event.ID,
		EffectKey: "recipient:" + strings.ToLower(*wallet.Address), EffectIndex: 0,
		ChainAssetID: asset.NativeAssetID, WalletID: wallet.WalletID,
		Address: strings.ToLower(*wallet.Address), Amount: exact, RawAmount: rawAtomic.String(),
		Kind: kind, Metadata: datatypes.JSON([]byte(`{}`)),
		CreatedAt: now,
	}
	if err := db.Omit(clause.Associations).Create(&effect).Error; err != nil {
		t.Fatalf("create native observation effect: %v", err)
	}
	return rawAtomic.String()
}
