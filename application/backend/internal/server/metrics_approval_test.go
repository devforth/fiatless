package server

import (
	"testing"

	"github.com/google/uuid"
)

// What the payout approval alerts read: today's payouts that left without a person, what people approved and who
// approved most, as the runtime reads them. The sweep and the gas top-up beside them change none of it.
func TestThePayoutApprovalGaugesReadMerchantPayoutsAlone(t *testing.T) {
	db, n := evmMoneyNetwork(t)
	payout := func(usd, destination string, reason, approvedBy any) {
		t.Helper()
		status := "queued"
		if reason != nil && approvedBy == nil {
			status = "needs_approval"
		}
		mustSeed(t, db, `
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, amount, destination_type, destination_address, fee_policy,
				status, next_attempt_at, requested_by, external_id, usd_value, approval_reason, approved_by, approved_at)
			SELECT ?, ?, asset.id, 1, 'address', ?, 'normal', ?,
			       CASE WHEN ? = 'queued' THEN now() END, 'approval gauges', gen_random_uuid()::text, ?::numeric, ?,
			       ?::text, CASE WHEN ?::text IS NOT NULL THEN clock_timestamp() END
			  FROM chain_assets AS asset WHERE asset.id = ?`,
			uuid.New(), n.blockchainID, destination, status, status, usd, reason, approvedBy, approvedBy, n.assetID)
	}
	const held = "over the 10,000 USD hourly limit (12,000 USD in the last hour)"
	payout("300", "0x00000000000000000000000000000000000000a1", nil, nil)
	payout("700", "0x00000000000000000000000000000000000000b2", nil, nil)
	payout("5000", "0x00000000000000000000000000000000000000c3", held, nil)
	payout("2000", "0x00000000000000000000000000000000000000d4", held, "alice@example.com")
	payout("1000", "0x00000000000000000000000000000000000000d4", held, "alice@example.com")
	payout("500", "0x00000000000000000000000000000000000000d4", held, "bob@example.com")
	n.sweep(t, n.depositWallet(t), "queued", 0, 0, "", "")
	n.gasTopUp(t, n.depositWallet(t), "queued", 0, 0)

	rendered := renderAsRuntime(t, db, nil)
	for series, want := range map[string]float64{
		"fiatless_payouts_without_approval_usd_today": 1000,
		"fiatless_payouts_without_approval_last_hour": 2,
		"fiatless_payout_destinations_today":          4,
		"fiatless_payouts_approved_usd_today":         3500,
		"fiatless_payout_approvals_by_one_person_10m": 2,
		"fiatless_payout_daily_limit_usd":             25000,
		"fiatless_payouts_awaiting_approval":          1,
	} {
		requireGauge(t, rendered, series, want, 0)
	}
}

// The approval wait alert reads the oldest payout waiting, from its request; with none waiting it reads 0, so the alert
// clears once the last one is decided.
func TestTheOldestApprovalWaitCountsFromTheRequest(t *testing.T) {
	db, n := evmMoneyNetwork(t)
	rendered := renderAsRuntime(t, db, nil)
	requireGauge(t, rendered, "fiatless_payouts_awaiting_approval", 0, 0)
	requireGauge(t, rendered, "fiatless_payout_approval_oldest_wait_seconds", 0, 0)
	for _, age := range []string{"2 hours", "10 minutes"} {
		mustSeed(t, db, `
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, amount, destination_type, destination_address, fee_policy,
				status, next_attempt_at, requested_by, external_id, usd_value, approval_reason, created_at)
			VALUES (?, ?, ?, 1, 'address', '0x00000000000000000000000000000000000000e5', 'normal', 'needs_approval',
			        NULL, 'approval gauges', gen_random_uuid()::text, 12000, 'over the hourly limit', now() - ?::interval)`,
			uuid.New(), n.blockchainID, n.assetID, age)
	}
	rendered = renderAsRuntime(t, db, nil)
	requireGauge(t, rendered, "fiatless_payouts_awaiting_approval", 2, 0)
	requireGauge(t, rendered, "fiatless_payout_approval_oldest_wait_seconds", 7200, 60)
}
