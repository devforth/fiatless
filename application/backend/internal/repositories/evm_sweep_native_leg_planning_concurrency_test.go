package repositories_test

import (
	"context"
	"errors"
	"math/big"
	"testing"
	"time"

	"fiatless/internal/evmsweep"
	"fiatless/internal/models"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

type hookedNativePlanningNode struct {
	*fakeNativePlanningNode
	beforeEstimate func()
}

func (node *hookedNativePlanningNode) EstimateGasAtCanonicalHash(
	ctx context.Context,
	call ethereum.CallMsg,
	hash common.Hash,
) (uint64, error) {
	if node.beforeEstimate != nil {
		node.beforeEstimate()
	}
	return node.fakeNativePlanningNode.EstimateGasAtCanonicalHash(ctx, call, hash)
}

func TestEVMSweepNativeLegPlanningConcurrentIdentical(t *testing.T) {
	t.Parallel()
	fixture := newNativeObservationFixture(t, "1")
	observation := observeNativePlanningBalance(
		t, fixture, big.NewInt(1_000_000_000_000_000_000),
	)
	ready := make(chan struct{}, 2)
	release := make(chan struct{})
	hook := func() {
		ready <- struct{}{}
		<-release
	}
	firstNode := &hookedNativePlanningNode{
		fakeNativePlanningNode: &fakeNativePlanningNode{
			chainID: big.NewInt(8453), header: &types.Header{Number: big.NewInt(fixture.block.Position)},
			gasEstimate: 21_000, gasPrice: big.NewInt(2),
		},
		beforeEstimate: hook,
	}
	secondNode := &hookedNativePlanningNode{
		fakeNativePlanningNode: &fakeNativePlanningNode{
			chainID: big.NewInt(8453), header: &types.Header{Number: big.NewInt(fixture.block.Position)},
			gasEstimate: 21_000, gasPrice: big.NewInt(2),
		},
		beforeEstimate: hook,
	}
	firstNetwork := nativePlanningNetwork(t, fixture, "concurrent-fee-rpc", firstNode)
	secondNetwork := nativePlanningNetwork(t, fixture, "concurrent-fee-rpc", secondNode)
	type result struct {
		plan     models.EVMSweepNativePlan
		replayed bool
		err      error
	}
	results := make(chan result, 2)
	ctx := t.Context()
	for _, network := range []evmsweep.NativePlanningNetwork{firstNetwork, secondNetwork} {
		network := network
		go func() {
			plan, replayed, err := fixture.store.PlanNativeLeg(
				ctx, fixture.item.ID, observation.ID, network,
			)
			results <- result{plan: plan, replayed: replayed, err: err}
		}()
	}
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for range 2 {
		select {
		case <-ready:
		case <-timer.C:
			close(release)
			t.Fatal("concurrent identical planners did not both reach fee estimation")
		}
	}
	close(release)

	var created, replayed int
	var planID string
	for range 2 {
		outcome := <-results
		if outcome.err != nil {
			t.Fatalf("concurrent identical planner error = %v", outcome.err)
		}
		if outcome.replayed {
			replayed++
		} else {
			created++
		}
		if planID == "" {
			planID = outcome.plan.ID.String()
		} else if outcome.plan.ID.String() != planID {
			t.Fatalf("concurrent identical plan IDs = %s / %s", planID, outcome.plan.ID)
		}
	}
	if created != 1 || replayed != 1 {
		t.Fatalf("concurrent identical created/replayed = %d/%d, want 1/1", created, replayed)
	}
	if count := nativePlanningPlanCount(t, fixture); count != 1 {
		t.Fatalf("concurrent identical plan count = %d", count)
	}
}

func TestEVMSweepNativeLegPlanningConcurrentConflictingFeeEvidence(t *testing.T) {
	t.Parallel()
	fixture := newNativeObservationFixture(t, "1")
	observation := observeNativePlanningBalance(
		t, fixture, big.NewInt(1_000_000_000_000_000_000),
	)
	ready := make(chan struct{}, 2)
	release := make(chan struct{})
	hook := func() {
		ready <- struct{}{}
		<-release
	}
	firstNode := &hookedNativePlanningNode{
		fakeNativePlanningNode: &fakeNativePlanningNode{
			chainID: big.NewInt(8453), header: &types.Header{Number: big.NewInt(fixture.block.Position)},
			gasEstimate: 21_000, gasPrice: big.NewInt(2),
		},
		beforeEstimate: hook,
	}
	secondNode := &hookedNativePlanningNode{
		fakeNativePlanningNode: &fakeNativePlanningNode{
			chainID: big.NewInt(8453), header: &types.Header{Number: big.NewInt(fixture.block.Position)},
			gasEstimate: 21_000, gasPrice: big.NewInt(3),
		},
		beforeEstimate: hook,
	}
	firstNetwork := nativePlanningNetwork(t, fixture, "conflicting-fee-rpc", firstNode)
	secondNetwork := nativePlanningNetwork(t, fixture, "conflicting-fee-rpc", secondNode)
	type result struct {
		plan     models.EVMSweepNativePlan
		replayed bool
		err      error
	}
	results := make(chan result, 2)
	ctx := t.Context()
	for _, network := range []evmsweep.NativePlanningNetwork{firstNetwork, secondNetwork} {
		network := network
		go func() {
			plan, replayed, err := fixture.store.PlanNativeLeg(
				ctx, fixture.item.ID, observation.ID, network,
			)
			results <- result{plan: plan, replayed: replayed, err: err}
		}()
	}
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for range 2 {
		select {
		case <-ready:
		case <-timer.C:
			close(release)
			t.Fatal("conflicting planners did not both reach fee estimation")
		}
	}
	close(release)

	var succeeded models.EVMSweepNativePlan
	var successes, conflicts int
	for range 2 {
		outcome := <-results
		switch {
		case outcome.err == nil:
			if outcome.replayed {
				t.Fatal("conflicting first-writer result was reported as a replay")
			}
			succeeded = outcome.plan
			successes++
		case errors.Is(outcome.err, evmsweep.ErrNativePlanConflict):
			if outcome.replayed {
				t.Fatal("conflicting loser was reported as a replay")
			}
			conflicts++
		default:
			t.Fatalf("unexpected conflicting planner error = %T %v", outcome.err, outcome.err)
		}
	}
	if successes != 1 || conflicts != 1 {
		t.Fatalf("conflicting planner successes/conflicts = %d/%d, want 1/1", successes, conflicts)
	}
	var persisted models.EVMSweepNativePlan
	if err := fixture.db.Where("evm_sweep_item_id = ?", fixture.item.ID).
		Take(&persisted).Error; err != nil {
		t.Fatal(err)
	}
	if persisted.ID != succeeded.ID ||
		persisted.LegacyGasPriceAtomic.Cmp(succeeded.LegacyGasPriceAtomic) != 0 ||
		persisted.MaximumFeeAtomic.Cmp(succeeded.MaximumFeeAtomic) != 0 ||
		persisted.AmountAtomic.Cmp(succeeded.AmountAtomic) != 0 {
		t.Fatalf("persisted first-writer plan = %+v, successful result = %+v", persisted, succeeded)
	}
	if count := nativePlanningPlanCount(t, fixture); count != 1 {
		t.Fatalf("conflicting plan count = %d", count)
	}
}

func TestEVMSweepNativeLegPlanningRejectsEffectMutationDuringFeeRPC(t *testing.T) {
	t.Parallel()
	fixture := newNativeObservationFixture(t, "1")
	observation := observeNativePlanningBalance(
		t, fixture, big.NewInt(1_000_000_000_000_000_000),
	)
	node := &hookedNativePlanningNode{
		fakeNativePlanningNode: &fakeNativePlanningNode{
			chainID: big.NewInt(8453), header: &types.Header{Number: big.NewInt(fixture.block.Position)},
			gasEstimate: 21_000, gasPrice: big.NewInt(2),
		},
		beforeEstimate: func() {
			seedNativeObservationEffect(
				t, fixture.db, fixture.asset, fixture.wallet, fixture.block,
				fixture.policyID, "0.1",
			)
		},
	}
	_, replayed, err := fixture.store.PlanNativeLeg(
		t.Context(), fixture.item.ID, observation.ID,
		nativePlanningNetwork(t, fixture, "effect-drift-fee-rpc", node),
	)
	// The block is still canonical: back-pressure, so the lane observes again uncharged.
	if !errors.Is(err, evmsweep.ErrCheckpointUnavailable) || replayed {
		t.Fatalf("effect-mutated native plan = replayed:%t err:%T %v", replayed, err, err)
	}
	if count := nativePlanningPlanCount(t, fixture); count != 0 {
		t.Fatalf("effect-mutated native plan count = %d", count)
	}
	var item models.EVMSweepItem
	if dbErr := fixture.db.First(&item, "id = ?", fixture.item.ID).Error; dbErr != nil ||
		item.Status != models.EVMSweepItemStatusQueued || item.SkipReasonCode != nil {
		t.Fatalf("effect-mutated item = %+v err:%v", item, dbErr)
	}
}

func TestEVMSweepNativeLegPlanningRejectsCheckpointStaleDuringFeeRPC(t *testing.T) {
	t.Parallel()
	fixture := newNativeObservationFixture(t, "1")
	observation := observeNativePlanningBalance(
		t, fixture, big.NewInt(1_000_000_000_000_000_000),
	)
	node := &hookedNativePlanningNode{
		fakeNativePlanningNode: &fakeNativePlanningNode{
			chainID: big.NewInt(8453), header: &types.Header{Number: big.NewInt(fixture.block.Position)},
			gasEstimate: 21_000, gasPrice: big.NewInt(2),
		},
		beforeEstimate: func() {
			result := fixture.db.Model(&models.ChainSyncCheckpoint{}).
				Where("id = ?", fixture.checkpoint.ID).Update("scanner_stale", true)
			if result.Error != nil || result.RowsAffected != 1 {
				t.Fatalf("make native planning checkpoint stale: rows=%d err=%v",
					result.RowsAffected, result.Error)
			}
		},
	}
	_, replayed, err := fixture.store.PlanNativeLeg(
		t.Context(), fixture.item.ID, observation.ID,
		nativePlanningNetwork(t, fixture, "stale-checkpoint-fee-rpc", node),
	)
	if !errors.Is(err, evmsweep.ErrCheckpointUnavailable) || replayed {
		t.Fatalf("checkpoint-stale native plan = replayed:%t err:%T %v", replayed, err, err)
	}
	if count := nativePlanningPlanCount(t, fixture); count != 0 {
		t.Fatalf("checkpoint-stale native plan count = %d", count)
	}
}
