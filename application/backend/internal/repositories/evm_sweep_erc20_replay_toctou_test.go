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
	"github.com/google/uuid"
)

type erc20ReplayAdmissionHookNode struct {
	*fakeERC20PlanningNode
	afterCall func()
}

func (node *erc20ReplayAdmissionHookNode) CallAtCanonicalHash(
	ctx context.Context,
	call ethereum.CallMsg,
	hash common.Hash,
) ([]byte, error) {
	result, err := node.fakeERC20PlanningNode.CallAtCanonicalHash(ctx, call, hash)
	if err == nil && node.afterCall != nil {
		node.afterCall()
	}
	return result, err
}

func TestEVMSweepERC20ReplayRejectsDatabaseMutationDuringAdmission(t *testing.T) {
	t.Parallel()
	t.Run("checkpoint becomes stale", func(t *testing.T) {
		fixture := newERC20ObservationFixture(t, "2", "1")
		observation := observeERC20PlanningBalances(
			t, fixture, big.NewInt(2_000_000), big.NewInt(1_000_000_000_000_000_000),
		)
		first := planERC20Generation(t, fixture, observation, "initial-checkpoint-rpc")
		node := &erc20ReplayAdmissionHookNode{
			fakeERC20PlanningNode: &fakeERC20PlanningNode{chainID: big.NewInt(8453)},
			afterCall: func() {
				result := fixture.db.Model(&models.ChainSyncCheckpoint{}).
					Where("id = ?", fixture.checkpoint.ID).Update("scanner_stale", true)
				if result.Error != nil || result.RowsAffected != 1 {
					t.Fatalf("make replay checkpoint stale: rows=%d err=%v",
						result.RowsAffected, result.Error)
				}
			},
		}

		plan, legs, replayed, err := fixture.store.PlanERC20Legs(
			t.Context(), fixture.item.ID, observation.ID,
			erc20PlanningNetwork(t, fixture, "replay-checkpoint-rpc", node, erc20PlanningPolicy()),
		)
		if !errors.Is(err, evmsweep.ErrCheckpointUnavailable) || replayed ||
			plan.ID != uuid.Nil || len(legs) != 0 || len(node.callProbes) != 1 {
			t.Fatalf("checkpoint-mutated replay returned old plan %s/%s: legs=%d replayed=%t err=%T %v",
				plan.ID, first.ID, len(legs), replayed, err, err)
		}
		assertERC20PlanningCounts(t, fixture, 1, 1)
	})

	t.Run("newer generation is persisted", func(t *testing.T) {
		fixture := newERC20ObservationFixture(t, "2", "1")
		observation := observeERC20PlanningBalances(
			t, fixture, big.NewInt(2_000_000), big.NewInt(1_000_000_000_000_000_000),
		)
		first := planERC20Generation(t, fixture, observation, "initial-generation-rpc")
		var newer models.EVMSweepERC20Plan
		node := &erc20ReplayAdmissionHookNode{
			fakeERC20PlanningNode: &fakeERC20PlanningNode{chainID: big.NewInt(8453)},
			afterCall: func() {
				block := advanceERC20FreshnessReference(t, fixture, 1)
				newerObservation, replayed, err := fixture.store.ObserveERC20Balances(
					t.Context(), fixture.item.ID,
					erc20ObservationNetwork(t, fixture, "newer-balance-rpc", &fakeERC20BalanceNode{
						chainID: big.NewInt(8453), tokenBalance: big.NewInt(2_000_000),
						nativeBalance: big.NewInt(1_000_000_000_000_000_000),
					}),
				)
				if err != nil || replayed || newerObservation.BlockID != block.ID {
					t.Fatalf("create newer replay observation = %+v replayed:%t err:%v",
						newerObservation, replayed, err)
				}
				newer = planERC20Generation(t, fixture, newerObservation, "newer-generation-rpc")
			},
		}

		plan, legs, replayed, err := fixture.store.PlanERC20Legs(
			t.Context(), fixture.item.ID, observation.ID,
			erc20PlanningNetwork(t, fixture, "replay-generation-rpc", node, erc20PlanningPolicy()),
		)
		if !errors.Is(err, evmsweep.ErrERC20PlanStale) || replayed ||
			plan.ID != uuid.Nil || len(legs) != 0 || len(node.callProbes) != 1 ||
			first.PlanGeneration != 1 || newer.PlanGeneration != 2 || newer.ID == first.ID {
			t.Fatalf("generation-mutated replay returned old plan %s/%s: newer=%+v legs=%d replayed=%t err=%T %v",
				plan.ID, first.ID, newer, len(legs), replayed, err, err)
		}
		assertERC20PlanningCounts(t, fixture, 2, 2)
	})
}

func TestEVMSweepERC20ReplayRejectsQuoteExpiryDuringAdmission(t *testing.T) {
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
	first := planERC20Generation(t, fixture, observation, "initial-expiry-rpc")
	node := &erc20ReplayAdmissionHookNode{
		fakeERC20PlanningNode: &fakeERC20PlanningNode{chainID: big.NewInt(8453)},
		afterCall: func() {
			time.Sleep(evmsweep.MinimumProviderQuoteMaxAge + 100*time.Millisecond)
		},
	}

	plan, legs, replayed, err := fixture.store.PlanERC20Legs(
		t.Context(), fixture.item.ID, observation.ID,
		erc20PlanningNetwork(t, fixture, "replay-expiry-rpc", node, erc20PlanningPolicy()),
	)
	if !errors.Is(err, evmsweep.ErrPlanningEvidenceExpired) || replayed ||
		plan.ID != uuid.Nil || len(legs) != 0 || len(node.callProbes) != 1 {
		t.Fatalf("quote-expired replay returned old plan %s/%s: legs=%d replayed=%t err=%T %v",
			plan.ID, first.ID, len(legs), replayed, err, err)
	}
	assertERC20PlanningCounts(t, fixture, 1, 1)
}
