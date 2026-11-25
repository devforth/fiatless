package repositories_test

import (
	"errors"
	"math/big"
	"testing"
	"time"

	"fiatless/internal/evmsweep"
	"fiatless/internal/models"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

func TestEVMSweepNativePlanningRejectsOlderGenerationReplay(t *testing.T) {
	t.Parallel()
	fixture := newNativeObservationFixture(t, "1")
	firstObservation := observeNativePlanningBalance(
		t, fixture, big.NewInt(1_000_000_000_000_000_000),
	)
	first := planNativeGeneration(t, fixture, firstObservation, "older-native-generation-rpc")
	secondBlock := advanceNativeFreshnessReference(t, fixture, 1)
	secondObservation, replayed, err := fixture.store.ObserveNativeBalance(
		t.Context(), fixture.item.ID,
		nativeObservationNetwork(t, fixture, "newer-native-balance-rpc", &fakeNativeBalanceNode{
			chainID: big.NewInt(8453), balance: big.NewInt(1_000_000_000_000_000_000),
			wantHash: common.HexToHash(*secondBlock.BlockHash),
		}),
	)
	if err != nil || replayed {
		t.Fatalf("newer native observation = replayed:%t err:%v", replayed, err)
	}
	second := planNativeGeneration(t, fixture, secondObservation, "newer-native-generation-rpc")
	if first.PlanGeneration != 1 || second.PlanGeneration != 2 {
		t.Fatalf("native generations = %d/%d", first.PlanGeneration, second.PlanGeneration)
	}

	unused := &fakeNativePlanningNode{chainErr: errors.New("older generation must not call RPC")}
	_, replayed, err = fixture.store.PlanNativeLeg(
		t.Context(), fixture.item.ID, firstObservation.ID,
		nativePlanningNetwork(t, fixture, "unused-older-native-rpc", unused),
	)
	if !errors.Is(err, evmsweep.ErrNativePlanStale) || replayed {
		t.Fatalf("older native generation replay = replayed:%t err:%T %v", replayed, err, err)
	}
	if unused.chainCalls != 0 || unused.headerCalls != 0 || unused.estimateCalls != 0 ||
		unused.gasPriceCalls != 0 || unused.tipCalls != 0 {
		t.Fatalf("older native generation called RPC = %+v", unused)
	}
	if count := nativePlanningPlanCount(t, fixture); count != 2 {
		t.Fatalf("older native replay generation count = %d", count)
	}
}

func TestEVMSweepERC20PlanningRejectsOlderGenerationReplay(t *testing.T) {
	t.Parallel()
	fixture := newERC20ObservationFixture(t, "2", "1")
	firstObservation := observeERC20PlanningBalances(
		t, fixture, big.NewInt(2_000_000), big.NewInt(1_000_000_000_000_000_000),
	)
	first := planERC20Generation(t, fixture, firstObservation, "older-erc20-generation-rpc")
	secondBlock := advanceERC20FreshnessReference(t, fixture, 1)
	secondObservation, replayed, err := fixture.store.ObserveERC20Balances(
		t.Context(), fixture.item.ID,
		erc20ObservationNetwork(t, fixture, "newer-erc20-balance-rpc", &fakeERC20BalanceNode{
			chainID: big.NewInt(8453), tokenBalance: big.NewInt(2_000_000),
			nativeBalance: big.NewInt(1_000_000_000_000_000_000),
		}),
	)
	if err != nil || replayed || secondObservation.BlockID != secondBlock.ID {
		t.Fatalf("newer ERC-20 observation = %+v replayed:%t err:%v",
			secondObservation, replayed, err)
	}
	second := planERC20Generation(t, fixture, secondObservation, "newer-erc20-generation-rpc")
	if first.PlanGeneration != 1 || second.PlanGeneration != 2 {
		t.Fatalf("ERC-20 generations = %d/%d", first.PlanGeneration, second.PlanGeneration)
	}

	unused := &fakeERC20PlanningNode{chainErr: errors.New("older generation must not call RPC")}
	_, _, replayed, err = fixture.store.PlanERC20Legs(
		t.Context(), fixture.item.ID, firstObservation.ID,
		erc20PlanningNetwork(t, fixture, "unused-older-erc20-rpc", unused, erc20PlanningPolicy()),
	)
	if !errors.Is(err, evmsweep.ErrERC20PlanStale) || replayed {
		t.Fatalf("older ERC-20 generation replay = replayed:%t err:%T %v", replayed, err, err)
	}
	assertERC20PlanningNodeUnused(t, unused)
	assertERC20PlanningCounts(t, fixture, 2, 2)
}

func TestEVMSweepNativeNoFeePlanExpiresWithObservation(t *testing.T) {
	policy := evmsweep.AssetPolicy{
		ChainID: 8453, AssetKey: "native", MinimumSweepAmount: "0.01", RetainAmount: "0",
		ObservationMaxAge:    evmsweep.MinimumObservationMaxAge,
		ReferenceMaxBlockGap: evmsweep.MinimumReferenceMaxBlockGap,
		ProviderQuoteMaxAge:  evmsweep.MinimumProviderQuoteMaxAge,
	}
	fixture := newNativeFreshnessFixture(t, "0.01", policy)
	observation := insertNativeFreshnessObservation(
		t, fixture, fixture.block,
		databaseClock(t, fixture.db).Add(-policy.ObservationMaxAge+2*time.Second),
	)
	first, replayed, err := fixture.store.PlanNativeLeg(
		t.Context(), fixture.item.ID, observation.ID,
		nativePlanningNetwork(t, fixture, "unused-no-fee-rpc", &fakeNativePlanningNode{}),
	)
	if err != nil || replayed || first.PlanGeneration != 1 || first.FeeQuoteStartedAt != nil ||
		first.Outcome != models.EVMSweepNativePlanOutcomeBelowThreshold {
		t.Fatalf("initial no-fee native plan = %+v replayed:%t err:%v", first, replayed, err)
	}
	ageSweepEvidence(t, fixture.db, "evm_sweep_balance_observations", observation.ID,
		3*time.Second, "observed_at")

	unused := &fakeNativePlanningNode{chainErr: errors.New("expired no-fee replay must not call RPC")}
	_, replayed, err = fixture.store.PlanNativeLeg(
		t.Context(), fixture.item.ID, observation.ID,
		nativePlanningNetwork(t, fixture, "unused-expired-no-fee-rpc", unused),
	)
	if !errors.Is(err, evmsweep.ErrPlanningEvidenceExpired) || replayed {
		t.Fatalf("expired no-fee native replay = replayed:%t err:%T %v", replayed, err, err)
	}
	if count := nativePlanningPlanCount(t, fixture); count != 1 {
		t.Fatalf("expired no-fee native generation count = %d", count)
	}
	var item models.EVMSweepItem
	if err := fixture.db.First(&item, "id = ?", fixture.item.ID).Error; err != nil {
		t.Fatal(err)
	}
	if item.Status != models.EVMSweepItemStatusSkipped || item.SkipReasonCode == nil ||
		*item.SkipReasonCode != string(models.EVMSweepNativePlanOutcomeBelowThreshold) {
		t.Fatalf("expired no-fee native item mutated = %+v", item)
	}
}

func planNativeGeneration(
	t *testing.T,
	fixture nativeObservationFixture,
	observation models.EVMSweepBalanceObservation,
	provider string,
) models.EVMSweepNativePlan {
	t.Helper()
	plan, replayed, err := fixture.store.PlanNativeLeg(
		t.Context(), fixture.item.ID, observation.ID,
		nativePlanningNetwork(t, fixture, provider, &fakeNativePlanningNode{
			chainID:     big.NewInt(8453),
			header:      &types.Header{Number: big.NewInt(observation.BlockPosition)},
			gasEstimate: 21_000, gasPrice: big.NewInt(2),
		}),
	)
	if err != nil || replayed {
		t.Fatalf("plan native generation = replayed:%t err:%v", replayed, err)
	}
	return plan
}

func planERC20Generation(
	t *testing.T,
	fixture erc20ObservationFixture,
	observation models.EVMSweepERC20BalanceObservation,
	provider string,
) models.EVMSweepERC20Plan {
	t.Helper()
	plan, legs, replayed, err := fixture.store.PlanERC20Legs(
		t.Context(), fixture.item.ID, observation.ID,
		erc20PlanningNetwork(t, fixture, provider, &fakeERC20PlanningNode{
			chainID: big.NewInt(8453), headerPosition: observation.BlockPosition,
			gasEstimates: []uint64{65_000}, gasPrice: big.NewInt(2),
		}, erc20PlanningPolicy()),
	)
	if err != nil || replayed || len(legs) != 1 {
		t.Fatalf("plan ERC-20 generation = legs:%d replayed:%t err:%v", len(legs), replayed, err)
	}
	return plan
}
