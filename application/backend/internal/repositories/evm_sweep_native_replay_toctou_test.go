package repositories_test

import (
	"context"
	"errors"
	"math/big"
	"sync"
	"testing"
	"time"

	"fiatless/internal/evmsweep"
	"fiatless/internal/models"

	"github.com/ethereum/go-ethereum/common"
)

type nativeReplayAdmissionHookNode struct {
	*fakeNativePlanningNode
	once       sync.Once
	beforeCode func()
}

func (node *nativeReplayAdmissionHookNode) CodeAtCanonicalHash(
	ctx context.Context,
	account common.Address,
	hash common.Hash,
) ([]byte, error) {
	node.once.Do(func() {
		if node.beforeCode != nil {
			node.beforeCode()
		}
	})
	return node.fakeNativePlanningNode.CodeAtCanonicalHash(ctx, account, hash)
}

func TestEVMSweepNativeReplayRejectsCheckpointMutationDuringAdmission(t *testing.T) {
	t.Parallel()
	fixture := newNativeObservationFixture(t, "1")
	observation := observeNativePlanningBalance(
		t, fixture, big.NewInt(1_000_000_000_000_000_000),
	)
	first := planNativeGeneration(t, fixture, observation, "checkpoint-replay-initial-rpc")

	node := &nativeReplayAdmissionHookNode{
		fakeNativePlanningNode: &fakeNativePlanningNode{chainID: big.NewInt(8453)},
		beforeCode: func() {
			result := fixture.db.Model(&models.ChainSyncCheckpoint{}).
				Where("id = ?", fixture.checkpoint.ID).
				Update("scanner_stale", true)
			if result.Error != nil || result.RowsAffected != 1 {
				t.Fatalf("make checkpoint stale during replay admission: rows=%d err=%v",
					result.RowsAffected, result.Error)
			}
		},
	}
	got, replayed, err := fixture.store.PlanNativeLeg(
		t.Context(), fixture.item.ID, observation.ID,
		nativePlanningNetwork(t, fixture, "checkpoint-replay-admission-rpc", node),
	)
	if !errors.Is(err, evmsweep.ErrCheckpointUnavailable) || replayed ||
		got.ID != (models.EVMSweepNativePlan{}).ID || len(node.codeAddresses) == 0 {
		t.Fatalf("checkpoint-mutated native replay = %+v replayed:%t err:%T %v calls:%d",
			got, replayed, err, err, len(node.codeAddresses))
	}
	if nativePlanningPlanCount(t, fixture) != 1 || first.PlanGeneration != 1 {
		t.Fatalf("checkpoint-mutated replay changed persisted generation %d", first.PlanGeneration)
	}
}

func TestEVMSweepNativeReplayRejectsNewerGenerationDuringAdmission(t *testing.T) {
	t.Parallel()
	fixture := newNativeObservationFixture(t, "1")
	firstObservation := observeNativePlanningBalance(
		t, fixture, big.NewInt(1_000_000_000_000_000_000),
	)
	first := planNativeGeneration(t, fixture, firstObservation, "generation-replay-initial-rpc")

	var second models.EVMSweepNativePlan
	node := &nativeReplayAdmissionHookNode{
		fakeNativePlanningNode: &fakeNativePlanningNode{chainID: big.NewInt(8453)},
		beforeCode: func() {
			secondBlock := advanceNativeFreshnessReference(t, fixture, 1)
			secondObservation, replayed, err := fixture.store.ObserveNativeBalance(
				t.Context(), fixture.item.ID,
				nativeObservationNetwork(t, fixture, "generation-replay-balance-rpc", &fakeNativeBalanceNode{
					chainID: big.NewInt(8453), balance: big.NewInt(1_000_000_000_000_000_000),
					wantHash: common.HexToHash(*secondBlock.BlockHash),
				}),
			)
			if err != nil || replayed {
				t.Fatalf("create newer observation during replay admission = replayed:%t err:%v",
					replayed, err)
			}
			second = planNativeGeneration(
				t, fixture, secondObservation, "generation-replay-newer-rpc",
			)
		},
	}
	got, replayed, err := fixture.store.PlanNativeLeg(
		t.Context(), fixture.item.ID, firstObservation.ID,
		nativePlanningNetwork(t, fixture, "generation-replay-admission-rpc", node),
	)
	if !errors.Is(err, evmsweep.ErrNativePlanStale) || replayed ||
		got.ID != (models.EVMSweepNativePlan{}).ID || len(node.codeAddresses) == 0 {
		t.Fatalf("newer-generation native replay = %+v replayed:%t err:%T %v calls:%d",
			got, replayed, err, err, len(node.codeAddresses))
	}
	if first.PlanGeneration != 1 || second.PlanGeneration != 2 ||
		nativePlanningPlanCount(t, fixture) != 2 {
		t.Fatalf("native replay generations = %d/%d", first.PlanGeneration, second.PlanGeneration)
	}
}

func TestEVMSweepNativeReplayRejectsQuoteExpiryDuringAdmission(t *testing.T) {
	policy := evmsweep.AssetPolicy{
		ChainID: 8453, AssetKey: "native", MinimumSweepAmount: "0.01", RetainAmount: "0",
		ObservationMaxAge:    evmsweep.MinimumObservationMaxAge,
		ReferenceMaxBlockGap: evmsweep.MinimumReferenceMaxBlockGap,
		ProviderQuoteMaxAge:  evmsweep.MinimumProviderQuoteMaxAge,
	}
	fixture := newNativeFreshnessFixture(t, "1", policy)
	observation := observeNativePlanningBalance(
		t, fixture, big.NewInt(1_000_000_000_000_000_000),
	)
	first := planNativeGeneration(t, fixture, observation, "expiring-replay-initial-rpc")

	node := &nativeReplayAdmissionHookNode{
		fakeNativePlanningNode: &fakeNativePlanningNode{chainID: big.NewInt(8453)},
		beforeCode: func() {
			time.Sleep(evmsweep.MinimumProviderQuoteMaxAge + 100*time.Millisecond)
		},
	}
	got, replayed, err := fixture.store.PlanNativeLeg(
		t.Context(), fixture.item.ID, observation.ID,
		nativePlanningNetwork(t, fixture, "expiring-replay-admission-rpc", node),
	)
	if !errors.Is(err, evmsweep.ErrPlanningEvidenceExpired) || replayed ||
		got.ID != (models.EVMSweepNativePlan{}).ID || len(node.codeAddresses) == 0 {
		t.Fatalf("quote-expired native replay = %+v replayed:%t err:%T %v calls:%d",
			got, replayed, err, err, len(node.codeAddresses))
	}
	if nativePlanningPlanCount(t, fixture) != 1 || first.PlanGeneration != 1 {
		t.Fatalf("quote-expired replay changed persisted generation %d", first.PlanGeneration)
	}
}
