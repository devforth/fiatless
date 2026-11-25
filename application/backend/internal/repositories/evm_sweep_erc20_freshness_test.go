package repositories_test

import (
	"errors"
	"math/big"
	"testing"
	"time"

	"fiatless/internal/evmsweep"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm/clause"
)

func TestEVMSweepERC20PlanningRejectsExpiredObservationWithoutRPC(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		arrange func(*testing.T, erc20ObservationFixture) models.EVMSweepERC20BalanceObservation
	}{
		{
			name: "database wall age",
			arrange: func(t *testing.T, fixture erc20ObservationFixture) models.EVMSweepERC20BalanceObservation {
				return insertERC20FreshnessObservation(
					t, fixture, fixture.block,
					databaseClock(t, fixture.db).Add(-evmsweep.DefaultObservationMaxAge-time.Second),
				)
			},
		},
		{
			name: "canonical block gap",
			arrange: func(t *testing.T, fixture erc20ObservationFixture) models.EVMSweepERC20BalanceObservation {
				observation := insertERC20FreshnessObservation(
					t, fixture, fixture.block, databaseClock(t, fixture.db),
				)
				advanceERC20FreshnessReference(
					t, fixture, evmsweep.DefaultReferenceMaxBlockGap+1,
				)
				return observation
			},
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := newERC20ObservationFixture(t, "2", "1")
			observation := testCase.arrange(t, fixture)
			node := &fakeERC20PlanningNode{chainErr: errors.New("freshness rejection must not call RPC")}
			_, _, replayed, err := fixture.store.PlanERC20Legs(
				t.Context(), fixture.item.ID, observation.ID,
				erc20PlanningNetwork(t, fixture, "unused-freshness-rpc", node, erc20PlanningPolicy()),
			)
			if !errors.Is(err, evmsweep.ErrPlanningEvidenceExpired) || replayed {
				t.Fatalf("ERC-20 freshness rejection = replayed:%t err:%T %v", replayed, err, err)
			}
			assertERC20PlanningNodeUnused(t, node)
			assertERC20PlanningRejectedWithoutMutation(t, fixture)
		})
	}
}

func TestEVMSweepERC20PlanningRejectsExpiredRetainedQuoteWithoutRPC(t *testing.T) {
	policy := evmsweep.AssetPolicy{
		ChainID: 8453, AssetKey: "evm:erc20:" + erc20ObservationContract,
		MinimumSweepAmount: "1", RetainAmount: "0",
		ObservationMaxAge:    evmsweep.MinimumObservationMaxAge,
		ReferenceMaxBlockGap: evmsweep.MinimumReferenceMaxBlockGap,
		ProviderQuoteMaxAge:  evmsweep.MinimumProviderQuoteMaxAge,
	}
	fixture := newERC20FreshnessFixture(t, "2", "1", policy)
	observation := observeERC20PlanningBalances(
		t, fixture, big.NewInt(2_000_000), big.NewInt(1_000_000_000_000_000_000),
	)
	first, legs, replayed, err := fixture.store.PlanERC20Legs(
		t.Context(), fixture.item.ID, observation.ID,
		erc20PlanningNetwork(t, fixture, "fresh-fee-rpc", &fakeERC20PlanningNode{
			chainID: big.NewInt(8453), headerPosition: observation.BlockPosition,
			gasEstimates: []uint64{65_000}, gasPrice: big.NewInt(2),
		}, erc20PlanningPolicy()),
	)
	if err != nil || replayed || len(legs) != 1 || first.PlanGeneration != 1 ||
		first.FeeQuoteStartedAt == nil {
		t.Fatalf("initial ERC-20 freshness plan = %+v legs:%+v replayed:%t err:%v",
			first, legs, replayed, err)
	}
	ageSweepEvidence(t, fixture.db, "evm_sweep_erc20_plans", first.ID,
		evmsweep.MinimumProviderQuoteMaxAge+time.Second, "planned_at", "fee_quote_started_at")

	replayNode := &fakeERC20PlanningNode{chainErr: errors.New("expired replay must not call RPC")}
	_, _, replayed, err = fixture.store.PlanERC20Legs(
		t.Context(), fixture.item.ID, observation.ID,
		erc20PlanningNetwork(t, fixture, "unused-expired-rpc", replayNode, erc20PlanningPolicy()),
	)
	if !errors.Is(err, evmsweep.ErrPlanningEvidenceExpired) || replayed {
		t.Fatalf("expired ERC-20 replay = replayed:%t err:%T %v", replayed, err, err)
	}
	assertERC20PlanningNodeUnused(t, replayNode)
	assertERC20PlanningCounts(t, fixture, 1, 1)
}

func TestEVMSweepERC20PlanningPersistsSecondGeneration(t *testing.T) {
	t.Parallel()
	fixture := newERC20ObservationFixture(t, "2", "1")
	firstObservation := observeERC20PlanningBalances(
		t, fixture, big.NewInt(2_000_000), big.NewInt(1_000_000_000_000_000_000),
	)
	first, firstLegs, replayed, err := fixture.store.PlanERC20Legs(
		t.Context(), fixture.item.ID, firstObservation.ID,
		erc20PlanningNetwork(t, fixture, "first-generation-rpc", &fakeERC20PlanningNode{
			chainID: big.NewInt(8453), headerPosition: firstObservation.BlockPosition,
			gasEstimates: []uint64{65_000}, gasPrice: big.NewInt(2),
		}, erc20PlanningPolicy()),
	)
	if err != nil || replayed || len(firstLegs) != 1 || first.PlanGeneration != 1 {
		t.Fatalf("first ERC-20 generation = %+v legs:%+v replayed:%t err:%v",
			first, firstLegs, replayed, err)
	}

	replayNode := &fakeERC20PlanningNode{chainID: big.NewInt(8453)}
	replayedPlan, replayedLegs, replayed, err := fixture.store.PlanERC20Legs(
		t.Context(), fixture.item.ID, firstObservation.ID,
		erc20PlanningNetwork(t, fixture, "unused-same-observation-rpc", replayNode, erc20PlanningPolicy()),
	)
	if err != nil || !replayed || replayedPlan.ID != first.ID ||
		replayedPlan.PlanGeneration != 1 || len(replayedLegs) != 1 {
		t.Fatalf("same-observation ERC-20 replay = %+v legs:%+v replayed:%t err:%v",
			replayedPlan, replayedLegs, replayed, err)
	}
	if replayNode.chainCalls != 1 || len(replayNode.codeProbes) != 2 ||
		len(replayNode.callProbes) != 1 || replayNode.headerCalls != 0 ||
		replayNode.estimateCalls != 0 || replayNode.gasPriceCalls != 0 || replayNode.tipCalls != 0 {
		t.Fatalf("same-observation ERC-20 replay admission RPC calls = %+v", replayNode)
	}

	secondBlock := advanceERC20FreshnessReference(t, fixture, 1)
	secondObservation, observationReplay, err := fixture.store.ObserveERC20Balances(
		t.Context(), fixture.item.ID,
		erc20ObservationNetwork(t, fixture, "second-balance-rpc", &fakeERC20BalanceNode{
			chainID: big.NewInt(8453), tokenBalance: big.NewInt(2_000_000),
			nativeBalance: big.NewInt(1_000_000_000_000_000_000),
		}),
	)
	if err != nil || observationReplay || secondObservation.ID == firstObservation.ID ||
		secondObservation.BlockID != secondBlock.ID {
		t.Fatalf("second ERC-20 observation = %+v replayed:%t err:%v",
			secondObservation, observationReplay, err)
	}
	second, secondLegs, replayed, err := fixture.store.PlanERC20Legs(
		t.Context(), fixture.item.ID, secondObservation.ID,
		erc20PlanningNetwork(t, fixture, "second-generation-rpc", &fakeERC20PlanningNode{
			chainID: big.NewInt(8453), headerPosition: secondObservation.BlockPosition,
			gasEstimates: []uint64{65_000}, gasPrice: big.NewInt(2),
		}, erc20PlanningPolicy()),
	)
	if err != nil || replayed || len(secondLegs) != 1 || second.PlanGeneration != 2 ||
		second.ID == first.ID {
		t.Fatalf("second ERC-20 generation = %+v legs:%+v replayed:%t err:%v",
			second, secondLegs, replayed, err)
	}
	assertERC20PlanningCounts(t, fixture, 2, 2)
	var plans []models.EVMSweepERC20Plan
	if err := fixture.db.Where("evm_sweep_item_id = ?", fixture.item.ID).
		Order("plan_generation").Find(&plans).Error; err != nil {
		t.Fatal(err)
	}
	if len(plans) != 2 || plans[0].ID != first.ID || plans[0].PlanGeneration != 1 ||
		plans[1].ID != second.ID || plans[1].PlanGeneration != 2 {
		t.Fatalf("retained ERC-20 generations = %+v", plans)
	}
}

func TestEVMSweepERC20SkipHasNoFeeQuote(t *testing.T) {
	t.Parallel()
	fixture := newERC20ObservationFixture(t, "1", "1")
	observation := observeERC20PlanningBalances(
		t, fixture, big.NewInt(1_000_000), big.NewInt(1_000_000_000_000_000_000),
	)
	first, legs, replayed, err := fixture.store.PlanERC20Legs(
		t.Context(), fixture.item.ID, observation.ID,
		erc20PlanningNetwork(t, fixture, "unused-skip-rpc", &fakeERC20PlanningNode{}, erc20PlanningPolicy()),
	)
	if err != nil || replayed || len(legs) != 0 || first.PlanGeneration != 1 ||
		first.FeeQuoteStartedAt != nil || first.Outcome != models.EVMSweepERC20PlanOutcomeBelowThreshold {
		t.Fatalf("ERC-20 freshness skip = %+v legs:%+v replayed:%t err:%v",
			first, legs, replayed, err)
	}
	replayNode := &fakeERC20PlanningNode{chainErr: errors.New("skip replay must not call RPC")}
	second, secondLegs, replayed, err := fixture.store.PlanERC20Legs(
		t.Context(), fixture.item.ID, observation.ID,
		erc20PlanningNetwork(t, fixture, "unused-skip-replay-rpc", replayNode, erc20PlanningPolicy()),
	)
	if err != nil || !replayed || len(secondLegs) != 0 || second.ID != first.ID ||
		second.FeeQuoteStartedAt != nil {
		t.Fatalf("ERC-20 skip replay = %+v legs:%+v replayed:%t err:%v",
			second, secondLegs, replayed, err)
	}
	assertERC20PlanningNodeUnused(t, replayNode)
}

func newERC20FreshnessFixture(
	t *testing.T,
	confirmedTokenAmount string,
	confirmedNativeAmount string,
	policy evmsweep.AssetPolicy,
) erc20ObservationFixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	asset := seedOutboundAssetFixture(t, db)
	wallet := newSweepDepositWallet(t, db, asset)
	ensureSweepFixtureEnabled(t, db, asset)
	policies, err := evmsweep.NewPolicySet([]evmsweep.AssetPolicy{policy})
	if err != nil {
		t.Fatal(err)
	}
	store, err := evmsweep.NewStore(db, policies)
	if err != nil {
		t.Fatal(err)
	}
	session, err := store.QueueSession(t.Context(), evmsweep.QueueSessionRequest{
		BlockchainID: asset.BlockchainID,
		ChainAssetID: asset.TokenAssetID, RequestToken: uuid.New(), CreatedBy: "erc20-freshness-test",
	})
	if err != nil {
		t.Fatalf("queue ERC-20 freshness session: %v", err)
	}
	lease, err := store.ClaimPlanningForNetworks(
		t.Context(), "erc20-freshness-planner", time.Minute, []uuid.UUID{asset.BlockchainID},
	)
	if err != nil {
		t.Fatalf("claim ERC-20 freshness session: %v", err)
	}
	page, err := store.AdvancePlanningPage(t.Context(), *lease, 10)
	if err != nil || !page.Completed || page.Enrolled != 1 {
		t.Fatalf("enroll ERC-20 freshness item = %+v err:%v", page, err)
	}
	var item models.EVMSweepItem
	if err := db.Where("session_id = ? AND status = 'queued'", session.ID).Take(&item).Error; err != nil {
		t.Fatal(err)
	}
	var checkpoint models.ChainSyncCheckpoint
	if err := db.Where("blockchain_id = ? AND stream = ?", asset.BlockchainID, "live:evm:canonical:v1").
		Take(&checkpoint).Error; err != nil {
		t.Fatal(err)
	}
	var block models.ChainBlock
	if checkpoint.LastBlockID == nil || db.Where("id = ?", checkpoint.LastBlockID).Take(&block).Error != nil {
		t.Fatal("load ERC-20 freshness block")
	}
	policyID := seedNativeObservationPolicy(t, db, asset.BlockchainID)
	fixture := erc20ObservationFixture{
		db: db, asset: asset, store: store, item: item, wallet: wallet,
		checkpoint: checkpoint, block: block, policyID: policyID,
	}
	fixture.confirmedTokenRaw = seedERC20ObservationEffect(
		t, fixture, asset.TokenAssetID, 6, confirmedTokenAmount,
		models.ChainEffectKindBalanceDelta,
	)
	fixture.confirmedNativeRaw = seedERC20ObservationEffect(
		t, fixture, asset.NativeAssetID, 18, confirmedNativeAmount,
		models.ChainEffectKindBalanceDelta,
	)
	return fixture
}

func insertERC20FreshnessObservation(
	t *testing.T,
	fixture erc20ObservationFixture,
	block models.ChainBlock,
	observedAt time.Time,
) models.EVMSweepERC20BalanceObservation {
	t.Helper()
	var checkpoint models.ChainSyncCheckpoint
	if err := fixture.db.First(&checkpoint, "id = ?", fixture.checkpoint.ID).Error; err != nil {
		t.Fatal(err)
	}
	token := testutil.MustParseExactAmount(fixture.confirmedTokenRaw)
	native := testutil.MustParseExactAmount(fixture.confirmedNativeRaw)
	observation := models.EVMSweepERC20BalanceObservation{
		ID: uuid.New(), EVMSweepItemID: fixture.item.ID,
		BlockchainID:       fixture.asset.BlockchainID,
		TokenChainAssetID:  fixture.asset.TokenAssetID,
		NativeChainAssetID: fixture.asset.NativeAssetID,
		CheckpointID:       checkpoint.ID, CheckpointVersion: checkpoint.Version,
		ConfirmationPolicyID: fixture.policyID, ConfirmationPolicyVersion: 1,
		BlockID: block.ID, BlockPosition: block.Position, BlockHash: *block.BlockHash,
		SourceAddress: fixture.item.SourceAddress, TokenContractAddress: erc20ObservationContract,
		EIP155ChainID: eip155Fence(8453), Provider: "freshness-rpc",
		ConfirmedEffectsTokenBalanceAtomic: token, NodeTokenBalanceAtomic: token,
		ConfirmedEffectsNativeBalanceAtomic: native, NodeNativeBalanceAtomic: native,
		ObservedAt: observedAt.UTC().Truncate(time.Microsecond),
	}
	if err := fixture.db.Omit(clause.Associations).Create(&observation).Error; err != nil {
		t.Fatalf("insert ERC-20 freshness observation: %v", err)
	}
	return observation
}

func advanceERC20FreshnessReference(
	t *testing.T,
	fixture erc20ObservationFixture,
	delta int64,
) models.ChainBlock {
	t.Helper()
	return advanceNativeFreshnessReference(t, nativeObservationFixture{
		db: fixture.db, asset: fixture.asset, checkpoint: fixture.checkpoint, block: fixture.block,
	}, delta)
}
