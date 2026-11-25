package repositories_test

import (
	"context"
	"errors"
	"math/big"
	"reflect"
	"testing"

	"fiatless/internal/evmoutbound"
	"fiatless/internal/evmsweep"
	"fiatless/internal/models"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

func TestEVMSweepNativeLegPlanningRejectsFeePolicyDriftWithoutRPC(t *testing.T) {
	t.Parallel()
	fixture := newNativeObservationFixture(t, "1")
	observation := observeNativePlanningBalance(
		t, fixture, big.NewInt(1_000_000_000_000_000_000),
	)
	policy := evmoutbound.NetworkPolicy{
		GasHeadroomBPS: 10_000, BaseFeeHeadroomBPS: 10_000,
		SlowFeeMultiplierBPS: 10_000, NormalFeeMultiplierBPS: 10_000,
		FastFeeMultiplierBPS: 10_000, MaximumGasLimit: 100_000,
		MaximumFeePerGasAtomic: big.NewInt(1_000),
		MaximumTotalFeeAtomic:  big.NewInt(100_000_000),
	}
	firstNode := &fakeNativePlanningNode{
		chainID:     big.NewInt(8453),
		header:      &types.Header{Number: big.NewInt(fixture.block.Position)},
		gasEstimate: 21_000,
		gasPrice:    big.NewInt(2),
	}
	firstNetwork, err := evmsweep.NewNativePlanningNetwork(
		fixture.asset.BlockchainID, 8453, "initial-policy-rpc", firstNode,
		policy, models.WithdrawalFeePolicyNormal,
	)
	if err != nil {
		t.Fatal(err)
	}
	first, replayed, err := fixture.store.PlanNativeLeg(
		context.Background(), fixture.item.ID, observation.ID, firstNetwork,
	)
	if err != nil || replayed || first.FeePolicyDigest == "" {
		t.Fatalf("initial native plan = %+v replayed:%t err:%v", first, replayed, err)
	}

	var before models.EVMSweepNativePlan
	if err := fixture.db.Where("evm_sweep_item_id = ?", fixture.item.ID).
		Take(&before).Error; err != nil {
		t.Fatal(err)
	}
	driftedPolicy := policy
	driftedPolicy.GasHeadroomBPS = 11_000
	driftedDigest, err := evmoutbound.NetworkPolicyDigest(
		driftedPolicy, models.WithdrawalFeePolicyNormal,
	)
	if err != nil || driftedDigest == before.FeePolicyDigest {
		t.Fatalf("drifted policy digest = %q err:%v", driftedDigest, err)
	}
	replayNode := &fakeNativePlanningNode{chainErr: errors.New("must not call drifted provider")}
	replayNetwork, err := evmsweep.NewNativePlanningNetwork(
		fixture.asset.BlockchainID, 8453, "drifted-policy-rpc", replayNode,
		driftedPolicy, models.WithdrawalFeePolicyNormal,
	)
	if err != nil {
		t.Fatal(err)
	}
	_, replayed, err = fixture.store.PlanNativeLeg(
		context.Background(), fixture.item.ID, observation.ID, replayNetwork,
	)
	if !errors.Is(err, evmsweep.ErrNativePlanConflict) || replayed {
		t.Fatalf("drifted policy replay = replayed:%t err:%T %v", replayed, err, err)
	}
	if replayNode.chainCalls != 0 || replayNode.headerCalls != 0 ||
		replayNode.estimateCalls != 0 || replayNode.gasPriceCalls != 0 ||
		replayNode.tipCalls != 0 {
		t.Fatalf("drifted policy replay called provider = %+v", replayNode)
	}
	if count := nativePlanningPlanCount(t, fixture); count != 1 {
		t.Fatalf("drifted policy replay row count = %d", count)
	}
	var after models.EVMSweepNativePlan
	if err := fixture.db.Where("evm_sweep_item_id = ?", fixture.item.ID).
		Take(&after).Error; err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(after, before) || after.FeePolicyDigest != first.FeePolicyDigest {
		t.Fatalf("drifted policy changed persisted plan: before=%+v after=%+v", before, after)
	}
}

func TestEVMSweepNativeLegPlanningRejectsDifferentExactHashPosition(t *testing.T) {
	t.Parallel()
	fixture := newNativeObservationFixture(t, "1")
	observation := observeNativePlanningBalance(
		t, fixture, big.NewInt(1_000_000_000_000_000_000),
	)
	node := &fakeNativePlanningNode{
		chainID: big.NewInt(8453),
		header:  &types.Header{Number: big.NewInt(observation.BlockPosition + 1)},
	}
	policy := evmoutbound.NetworkPolicy{
		GasHeadroomBPS: 10_000, BaseFeeHeadroomBPS: 10_000,
		SlowFeeMultiplierBPS: 10_000, NormalFeeMultiplierBPS: 10_000,
		FastFeeMultiplierBPS: 10_000, MaximumGasLimit: 100_000,
		MaximumFeePerGasAtomic: big.NewInt(1_000),
		MaximumTotalFeeAtomic:  big.NewInt(100_000_000),
	}
	network, err := evmsweep.NewNativePlanningNetwork(
		fixture.asset.BlockchainID, 8453, "wrong-position-rpc", node,
		policy, models.WithdrawalFeePolicyNormal,
	)
	if err != nil {
		t.Fatal(err)
	}

	_, replayed, err := fixture.store.PlanNativeLeg(
		context.Background(), fixture.item.ID, observation.ID, network,
	)
	if !errors.Is(err, evmsweep.ErrNativePlanNode) || replayed {
		t.Fatalf("different exact-hash position = replayed:%t err:%T %v", replayed, err, err)
	}
	wantHash := common.HexToHash(observation.BlockHash)
	if node.headerHash != wantHash {
		t.Fatalf("exact-hash request = %s, want %s", node.headerHash, wantHash)
	}
	if node.headerPosition != observation.BlockPosition {
		t.Fatalf("canonical header position request = %d, want %d",
			node.headerPosition, observation.BlockPosition)
	}
	if node.chainCalls != 1 || node.headerCalls != 1 || node.estimateCalls != 0 ||
		node.gasPriceCalls != 0 || node.tipCalls != 0 {
		t.Fatalf("different exact-hash position RPC calls = %+v", node)
	}
	assertNativePlanningRejectedWithoutMutation(t, fixture)
}
