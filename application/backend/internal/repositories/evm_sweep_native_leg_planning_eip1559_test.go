package repositories_test

import (
	"context"
	"errors"
	"math/big"
	"testing"

	"fiatless/internal/evmoutbound"
	"fiatless/internal/evmsweep"
	"fiatless/internal/models"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
)

func TestEVMSweepNativeLegPlanningPersistsEIP1559FeeEvidence(t *testing.T) {
	t.Parallel()
	fixture := newNativeObservationFixture(t, "1")
	nodeCeiling := big.NewInt(800_000_000_000_000_000)
	observation := observeNativePlanningBalance(t, fixture, nodeCeiling)
	planningNode := &fakeNativePlanningNode{
		chainID: big.NewInt(8453),
		header: &types.Header{
			Number: big.NewInt(fixture.block.Position), BaseFee: big.NewInt(100),
		},
		gasEstimate: 21_000,
		tip:         big.NewInt(3),
	}
	policy := evmoutbound.NetworkPolicy{
		GasHeadroomBPS: 12_000, BaseFeeHeadroomBPS: 15_000,
		SlowFeeMultiplierBPS: 10_000, NormalFeeMultiplierBPS: 20_000,
		FastFeeMultiplierBPS: 30_000, MaximumGasLimit: 100_000,
		MaximumFeePerGasAtomic: big.NewInt(1_000),
		MaximumTotalFeeAtomic:  big.NewInt(100_000_000),
	}
	network, err := evmsweep.NewNativePlanningNetwork(
		fixture.asset.BlockchainID, 8453, "eip1559-fee-rpc", planningNode,
		policy, models.WithdrawalFeePolicyNormal,
	)
	if err != nil {
		t.Fatal(err)
	}

	planned, replayed, err := fixture.store.PlanNativeLeg(
		context.Background(), fixture.item.ID, observation.ID, network,
	)
	if err != nil || replayed {
		t.Fatalf("EIP-1559 native plan = replayed:%t err:%v", replayed, err)
	}

	wantGasLimit := int64(25_200)
	wantTip := big.NewInt(6)
	wantFeePerGas := big.NewInt(156)
	wantMaximumFee := big.NewInt(3_931_200)
	wantAmount := new(big.Int).Sub(new(big.Int).Set(nodeCeiling), wantMaximumFee)
	if planned.Outcome != models.EVMSweepNativePlanOutcomeTransfer ||
		planned.FeeMode != models.EVMSweepFeeModeEIP1559 ||
		planned.FeePolicy != string(models.WithdrawalFeePolicyNormal) ||
		planned.FeeProvider != "eip1559-fee-rpc" ||
		planned.FeePolicyDigest == "" ||
		planned.FeeObservedBlockPosition != fixture.block.Position ||
		planned.FeeObservedBlockHash != observation.BlockHash ||
		planned.FeeObservedBaseFeeAtomic.Coefficient().Cmp(big.NewInt(100)) != 0 ||
		planned.GasLimit != wantGasLimit ||
		!planned.LegacyGasPriceAtomic.IsZero() ||
		planned.MaxPriorityFeeAtomic.Coefficient().Cmp(wantTip) != 0 ||
		planned.MaxFeePerGasAtomic.Coefficient().Cmp(wantFeePerGas) != 0 ||
		planned.MaximumFeeAtomic.Coefficient().Cmp(wantMaximumFee) != 0 ||
		planned.AmountAtomic.Coefficient().Cmp(wantAmount) != 0 {
		t.Fatalf("persisted EIP-1559 native plan = %+v", planned)
	}
	if planningNode.chainCalls != 1 || planningNode.headerCalls != 1 ||
		planningNode.estimateCalls != 1 || planningNode.gasPriceCalls != 0 ||
		planningNode.tipCalls != 1 {
		t.Fatalf("EIP-1559 planning RPC calls = chain:%d header:%d estimate:%d price:%d tip:%d",
			planningNode.chainCalls, planningNode.headerCalls, planningNode.estimateCalls,
			planningNode.gasPriceCalls, planningNode.tipCalls)
	}

	var persisted models.EVMSweepNativePlan
	if err := fixture.db.Where("evm_sweep_item_id = ?", fixture.item.ID).
		Take(&persisted).Error; err != nil || persisted.ID != planned.ID ||
		persisted.MaxPriorityFeeAtomic.Cmp(planned.MaxPriorityFeeAtomic) != 0 ||
		persisted.MaxFeePerGasAtomic.Cmp(planned.MaxFeePerGasAtomic) != 0 ||
		persisted.MaximumFeeAtomic.Cmp(planned.MaximumFeeAtomic) != 0 ||
		persisted.AmountAtomic.Cmp(planned.AmountAtomic) != 0 {
		t.Fatalf("load EIP-1559 native plan = %+v err:%v", persisted, err)
	}
	var item models.EVMSweepItem
	if err := fixture.db.First(&item, "id = ?", fixture.item.ID).Error; err != nil {
		t.Fatal(err)
	}
	if item.Status != models.EVMSweepItemStatusQueued || item.SkipReasonCode != nil {
		t.Fatalf("EIP-1559 plan changed item lane = %+v", item)
	}
}

func TestEVMSweepNativeLegPlanningRejectsInvalidNodeIdentityAndHeaderWithoutMutation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name            string
		node            func() *fakeNativePlanningNode
		wantError       error
		wantHeaderCalls int
	}{
		{
			name: "wrong chain identity",
			node: func() *fakeNativePlanningNode {
				return &fakeNativePlanningNode{chainID: big.NewInt(1)}
			},
			wantError: evmsweep.ErrNativePlanNode,
		},
		{
			name: "nil header",
			node: func() *fakeNativePlanningNode {
				return &fakeNativePlanningNode{chainID: big.NewInt(8453)}
			},
			wantHeaderCalls: 1,
		},
		{
			name: "invalid negative header",
			node: func() *fakeNativePlanningNode {
				return &fakeNativePlanningNode{
					chainID: big.NewInt(8453),
					header:  &types.Header{Number: big.NewInt(-1)},
				}
			},
			wantError:       evmsweep.ErrNativePlanNode,
			wantHeaderCalls: 1,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := newNativeObservationFixture(t, "1")
			observation := observeNativePlanningBalance(
				t, fixture, big.NewInt(1_000_000_000_000_000_000),
			)
			node := test.node()
			_, replayed, err := fixture.store.PlanNativeLeg(
				context.Background(), fixture.item.ID, observation.ID,
				nativePlanningNetwork(t, fixture, "invalid-head-rpc", node),
			)
			if replayed {
				t.Fatal("invalid node/header replayed a native plan")
			}
			if test.wantError != nil {
				if !errors.Is(err, test.wantError) {
					t.Fatalf("invalid native planning identity error = %T %v", err, err)
				}
			} else {
				var rpcErr *evmsweep.NativePlanningRPCError
				if !errors.As(err, &rpcErr) ||
					err.Error() != "EVM native sweep planning RPC failed" {
					t.Fatalf("invalid native planning header error = %T %v", err, err)
				}
			}
			if node.chainCalls != 1 || node.headerCalls != test.wantHeaderCalls ||
				node.estimateCalls != 0 || node.gasPriceCalls != 0 || node.tipCalls != 0 {
				t.Fatalf("invalid identity/header RPC calls = %+v", node)
			}
			assertNativePlanningRejectedWithoutMutation(t, fixture)
		})
	}
}

func TestEVMSweepNativeLegPlanningRejectsWrongObservationIDWithoutFallback(t *testing.T) {
	t.Parallel()
	fixture := newNativeObservationFixture(t, "1")
	observation := observeNativePlanningBalance(
		t, fixture, big.NewInt(1_000_000_000_000_000_000),
	)
	var observationCount int64
	if err := fixture.db.Model(&models.EVMSweepBalanceObservation{}).
		Where("evm_sweep_item_id = ?", fixture.item.ID).
		Count(&observationCount).Error; err != nil || observationCount != 1 {
		t.Fatalf("persisted observation count = %d err:%v", observationCount, err)
	}
	if observation.ID == uuid.Nil {
		t.Fatal("fixture persisted an empty observation ID")
	}

	node := &fakeNativePlanningNode{chainErr: errors.New("must not call wrong-observation provider")}
	_, replayed, err := fixture.store.PlanNativeLeg(
		context.Background(), fixture.item.ID, uuid.New(),
		nativePlanningNetwork(t, fixture, "wrong-observation-rpc", node),
	)
	if !errors.Is(err, evmsweep.ErrNativePlanStale) || replayed {
		t.Fatalf("wrong explicit observation = replayed:%t err:%T %v", replayed, err, err)
	}
	if node.chainCalls != 0 || node.headerCalls != 0 || node.estimateCalls != 0 ||
		node.gasPriceCalls != 0 || node.tipCalls != 0 {
		t.Fatalf("wrong observation selected latest/called RPC = %+v", node)
	}
	assertNativePlanningRejectedWithoutMutation(t, fixture)
}

func assertNativePlanningRejectedWithoutMutation(t *testing.T, fixture nativeObservationFixture) {
	t.Helper()
	if count := nativePlanningPlanCount(t, fixture); count != 0 {
		t.Fatalf("rejected native planning persisted %d plans", count)
	}
	var item models.EVMSweepItem
	if err := fixture.db.First(&item, "id = ?", fixture.item.ID).Error; err != nil {
		t.Fatal(err)
	}
	if item.Status != models.EVMSweepItemStatusQueued || item.SkipReasonCode != nil {
		t.Fatalf("rejected native planning changed item = %+v", item)
	}
}
