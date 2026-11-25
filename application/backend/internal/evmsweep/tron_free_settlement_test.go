package evmsweep

import "testing"

// Zero is a charged fee: the leg, item and hold settle with no posting behind them.
func TestAFreeTronConsolidationSettlesWithoutAFeePosting(t *testing.T) {
	t.Parallel()
	fixture := newTronSweepFixture(t)
	hash := fixture.sweepToBroadcast(t)
	fixture.observeOutcome(t, hash, 0, true)

	result := fixture.settle(t)
	if result == nil || result.Failed {
		t.Fatalf("settle = %+v, want a settled free sweep", result)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_leg_executions
		 WHERE blockchain_id = ? AND status = 'settled'`, fixture.blockchainID); got != 1 {
		t.Fatalf("settled executions = %d, want 1", got)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_items
		 WHERE blockchain_id = ? AND status = 'settled'`, fixture.blockchainID); got != 1 {
		t.Fatalf("settled items = %d, want 1", got)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_fee_settlements
		 WHERE blockchain_id = ? AND amount = 0 AND project_asset_posting_id IS NULL`,
		fixture.blockchainID); got != 1 {
		t.Fatalf("zero fee settlements without a posting = %d, want 1", got)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_fee_reservations
		 WHERE blockchain_id = ? AND status = 'consumed'
		   AND settlement_posting_id IS NULL`, fixture.blockchainID); got != 1 {
		t.Fatalf("fee holds consumed without a posting = %d, want 1", got)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM project_asset_postings
		 WHERE blockchain_id = ? AND role = 'network_fee'`, fixture.blockchainID); got != 0 {
		t.Fatalf("network_fee postings = %d, want none for a free transaction", got)
	}
}
