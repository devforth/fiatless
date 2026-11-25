package repositories_test

import (
	"context"
	"errors"
	"math/big"
	"testing"
	"time"

	"fiatless/internal/evmoutbound"
	"fiatless/internal/evmsweep"
	"fiatless/internal/models"

	"github.com/google/uuid"
)

func TestEVMSweepERC20LegPlanningPersistsExactEIP1559ArithmeticAndPolicyDigest(t *testing.T) {
	t.Parallel()
	fixture := newERC20ObservationFixture(t, "2", "1")
	observation := observeERC20PlanningBalances(
		t, fixture, big.NewInt(2_000_000), big.NewInt(1_000_000_000_000_000_000),
	)
	policy := evmoutbound.NetworkPolicy{
		GasHeadroomBPS: 12_000, BaseFeeHeadroomBPS: 15_000,
		SlowFeeMultiplierBPS: 10_000, NormalFeeMultiplierBPS: 20_000,
		FastFeeMultiplierBPS: 30_000, MaximumGasLimit: 100_000,
		MaximumFeePerGasAtomic: big.NewInt(1_000),
		MaximumTotalFeeAtomic:  big.NewInt(100_000_000),
	}
	node := &fakeERC20PlanningNode{
		chainID: big.NewInt(8453), headerPosition: observation.BlockPosition,
		baseFee: big.NewInt(100), gasEstimates: []uint64{65_000}, tip: big.NewInt(3),
	}

	plan, legs, replayed, err := fixture.store.PlanERC20Legs(
		t.Context(), fixture.item.ID, observation.ID,
		erc20PlanningNetwork(t, fixture, "eip1559-fee-rpc", node, policy),
	)
	if err != nil || replayed || len(legs) != 1 {
		t.Fatalf("EIP-1559 ERC-20 plan = replayed:%t legs:%d err:%v",
			replayed, len(legs), err)
	}
	wantDigest, err := evmoutbound.NetworkPolicyDigest(
		policy, models.WithdrawalFeePolicyNormal,
	)
	if err != nil {
		t.Fatal(err)
	}
	// 65,000 plus a write from zero, above the headroom's 78,000.
	wantGas := int64(87_100)
	wantTip := big.NewInt(6)
	wantCap := big.NewInt(156)
	wantFee := big.NewInt(13_587_600)
	leg := legs[0]
	if plan.FeePolicy != string(models.WithdrawalFeePolicyNormal) ||
		plan.FeePolicyDigest != wantDigest ||
		plan.AggregateMaximumFeeAtomic.Coefficient().Cmp(wantFee) != 0 ||
		leg.FeeMode != models.EVMSweepFeeModeEIP1559 ||
		leg.FeeObservedBaseFeeAtomic.Coefficient().Cmp(big.NewInt(100)) != 0 ||
		leg.GasLimit != wantGas || !leg.LegacyGasPriceAtomic.IsZero() ||
		leg.MaxPriorityFeeAtomic.Coefficient().Cmp(wantTip) != 0 ||
		leg.MaxFeePerGasAtomic.Coefficient().Cmp(wantCap) != 0 ||
		leg.MaximumFeeAtomic.Coefficient().Cmp(wantFee) != 0 {
		t.Fatalf("persisted EIP-1559 ERC-20 plan/leg = %+v / %+v", plan, leg)
	}
	if node.chainCalls != 1 || node.headerCalls != 1 || node.estimateCalls != 1 ||
		node.gasPriceCalls != 0 || node.tipCalls != 1 {
		t.Fatalf("EIP-1559 ERC-20 RPC calls = %+v", node)
	}
}

func TestEVMSweepERC20LegPlanningConcurrentConflictingFirstWriterWins(t *testing.T) {
	t.Parallel()
	fixture := newERC20ObservationFixture(t, "2", "1")
	observation := observeERC20PlanningBalances(
		t, fixture, big.NewInt(2_000_000), big.NewInt(1_000_000_000_000_000_000),
	)
	ready := make(chan struct{}, 2)
	release := make(chan struct{})
	hook := func(call int) {
		if call == 1 {
			ready <- struct{}{}
			<-release
		}
	}
	firstNode := &fakeERC20PlanningNode{
		chainID: big.NewInt(8453), headerPosition: observation.BlockPosition,
		gasEstimates: []uint64{65_000}, gasPrice: big.NewInt(2), beforeEstimate: hook,
	}
	secondNode := &fakeERC20PlanningNode{
		chainID: big.NewInt(8453), headerPosition: observation.BlockPosition,
		gasEstimates: []uint64{65_000}, gasPrice: big.NewInt(3), beforeEstimate: hook,
	}
	policy := erc20PlanningPolicy()
	networks := []evmsweep.ERC20PlanningNetwork{
		erc20PlanningNetwork(t, fixture, "concurrent-fee-rpc", firstNode, policy),
		erc20PlanningNetwork(t, fixture, "concurrent-fee-rpc", secondNode, policy),
	}
	type planningResult struct {
		plan     models.EVMSweepERC20Plan
		legs     []models.EVMSweepERC20PlanLeg
		replayed bool
		err      error
	}
	results := make(chan planningResult, 2)
	for _, network := range networks {
		network := network
		go func() {
			plan, legs, replayed, err := fixture.store.PlanERC20Legs(
				context.Background(), fixture.item.ID, observation.ID, network,
			)
			results <- planningResult{plan: plan, legs: legs, replayed: replayed, err: err}
		}()
	}
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for range 2 {
		select {
		case <-ready:
		case <-timer.C:
			close(release)
			t.Fatal("conflicting ERC-20 planners did not both reach gas estimation")
		}
	}
	close(release)

	var winner planningResult
	var successes, conflicts int
	for range 2 {
		result := <-results
		switch {
		case result.err == nil:
			if result.replayed || len(result.legs) != 1 {
				t.Fatalf("conflicting winner = replayed:%t legs:%d", result.replayed, len(result.legs))
			}
			winner = result
			successes++
		case errors.Is(result.err, evmsweep.ErrERC20PlanConflict):
			if result.replayed {
				t.Fatal("conflicting ERC-20 loser reported replay")
			}
			conflicts++
		default:
			t.Fatalf("conflicting ERC-20 planner error = %T %v", result.err, result.err)
		}
	}
	if successes != 1 || conflicts != 1 {
		t.Fatalf("conflicting ERC-20 successes/conflicts = %d/%d, want 1/1",
			successes, conflicts)
	}
	if winner.plan.ID == uuid.Nil {
		t.Fatal("conflicting ERC-20 winner has empty plan ID")
	}
	var persisted models.EVMSweepERC20Plan
	if err := fixture.db.Where("evm_sweep_item_id = ?", fixture.item.ID).
		Take(&persisted).Error; err != nil {
		t.Fatal(err)
	}
	var persistedLeg models.EVMSweepERC20PlanLeg
	if err := fixture.db.Where("erc20_plan_id = ?", persisted.ID).
		Take(&persistedLeg).Error; err != nil {
		t.Fatal(err)
	}
	if persisted.ID != winner.plan.ID || persistedLeg.ID != winner.legs[0].ID ||
		persisted.AggregateMaximumFeeAtomic.Cmp(winner.plan.AggregateMaximumFeeAtomic) != 0 ||
		persistedLeg.LegacyGasPriceAtomic.Cmp(winner.legs[0].LegacyGasPriceAtomic) != 0 ||
		persistedLeg.MaximumFeeAtomic.Cmp(winner.legs[0].MaximumFeeAtomic) != 0 {
		t.Fatalf("persisted ERC-20 first writer = %+v/%+v, winner = %+v/%+v",
			persisted, persistedLeg, winner.plan, winner.legs[0])
	}
	assertERC20PlanningCounts(t, fixture, 1, 1)
}
