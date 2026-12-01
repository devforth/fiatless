package sweeps

import (
	"context"
	"testing"

	"github.com/ethereum/go-ethereum/common"
)

// ATTACK S3: each gas top-up holds the treasury's lane until it confirms, so a network keeps at most maxLiveTopUps of
// them live; a token wallet past the cap waits for a later pass, and no pass adds one while the cap is full.
func TestAPassKeepsTheNetworksLiveGasTopUpsUnderTheCap(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newPlannerFixture(t, evmPlannerSeed())
	node := newPlannerEVMNode(f.seed.treasury)
	for range maxLiveTopUps + 1 {
		wallet, address := f.wallet(t, f.token)
		f.credit(t, wallet, f.token, "9")
		node.tokens[common.HexToAddress(address)] = units(9_000_000)
	}
	planner := f.planner(t, f.evmFamily(node))
	topUps := func() int64 {
		return f.count(t, `SELECT count(*) FROM withdrawals WHERE kind = 'gas_top_up' AND status = 'queued'`)
	}
	outcome, err := planner.RunNow(ctx, f.network)
	if err != nil {
		t.Fatal(err)
	}
	if got := topUps(); got != maxLiveTopUps || outcome.Reasons[ReasonWaiting] != 1 {
		t.Fatalf("a pass queued %d top-ups with reasons %v, want %d and one wallet waiting", got, outcome.Reasons,
			maxLiveTopUps)
	}
	if _, err := planner.RunNow(ctx, f.network); err != nil {
		t.Fatal(err)
	}
	if got := topUps(); got != maxLiveTopUps {
		t.Fatalf("a pass over a full cap queued %d top-ups, want %d", got, maxLiveTopUps)
	}
}
