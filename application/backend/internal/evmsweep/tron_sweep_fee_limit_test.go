package evmsweep

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
)

// A node's quote alone sets a token leg's ceiling and the treasury's top-up beside it (round 30 C-19): past
// TRON_OUTBOUND_FEE_LIMIT_SUN the token's sweep waits unplanned with its item uncharged, as the token's payouts wait;
// at the limit it plans.
func TestATronTokenSweepPastThePayoutFeeLimitWaitsUnchargedThenPlans(t *testing.T) {
	t.Parallel()
	f := newTronTRC20SweepFixture(t)
	ctx := context.Background()
	if err := f.worker.QueueSessions(ctx); err != nil {
		t.Fatalf("queue the Tron sweep sessions: %v", err)
	}
	for planned := 0; planned < 2; planned++ {
		lease, err := f.store.ClaimPlanningForNetworks(ctx, "tron-planner", time.Minute, []uuid.UUID{f.blockchainID})
		if err != nil || lease == nil {
			t.Fatalf("claim planning round %d: lease=%v err=%v", planned, lease, err)
		}
		if _, err := f.store.AdvancePlanningPage(ctx, *lease, 50); err != nil {
			t.Fatalf("advance planning round %d: %v", planned, err)
		}
	}
	// The fee limit the fixture's token leg signs: its ceiling less 400 bytes of bandwidth at 1,000 sun.
	const feeLimit = trc20FixtureTokenCeilingSun - 400*1000
	tokenItem := `SELECT status || '/' || attempt_count || '/' ||
	                     (SELECT count(*) FROM evm_sweep_erc20_plan_legs WHERE blockchain_id = item.blockchain_id)
	                FROM evm_sweep_items AS item WHERE blockchain_id = ? AND chain_asset_id = ?`
	before := f.text(t, tokenItem, f.blockchainID, f.tokenAsset)

	planning := f.worker.planning
	f.worker.planning = planning.WithFeeLimit(feeLimit - 1)
	if err := f.worker.ReserveNext(ctx); err != nil {
		t.Fatalf("a token sweep past the fee limit failed the pass: %v", err)
	}
	if got := f.text(t, tokenItem, f.blockchainID, f.tokenAsset); got != before || got != "queued/0/0" {
		t.Fatalf("past the fee limit the token item is %s (before %s), want queued/0/0: unplanned and uncharged", got,
			before)
	}

	f.worker.planning = planning.WithFeeLimit(feeLimit)
	if err := f.worker.ReserveNext(ctx); err != nil {
		t.Fatalf("reserve the token sweep at the fee limit: %v", err)
	}
	if got := f.scalar(t, `SELECT count(*) FROM evm_sweep_erc20_plan_legs WHERE blockchain_id = ?`,
		f.blockchainID); got != 2 {
		t.Fatalf("at the fee limit the plan has %d legs, want the top-up and the token transfer", got)
	}
}
