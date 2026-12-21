package server

import (
	"strings"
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
	// The daily limit's window: before today's 00:00 UTC counts, 24 hours and a minute ago does not. In the first hour
	// of a UTC day a second before midnight is in the last hour too, so the row goes an hour and a minute back then.
	for at, usd := range map[string]string{
		"LEAST(date_trunc('day', clock_timestamp(), 'UTC') - interval '1 second', " +
			"clock_timestamp() - interval '61 minutes')": "400",
		"clock_timestamp() - interval '24 hours 1 minute'": "9000",
	} {
		mustSeed(t, db, `
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, amount, destination_type, destination_address, fee_policy,
				status, next_attempt_at, requested_by, external_id, usd_value, created_at, updated_at)
			VALUES (?, ?, ?, 1, 'address', '0x00000000000000000000000000000000000000f6', 'normal', 'queued', now(),
			        'approval gauges', gen_random_uuid()::text, ?::numeric, `+at+`, `+at+`)`,
			uuid.New(), n.blockchainID, n.assetID, usd)
	}

	rendered := renderAsRuntime(t, db, nil)
	for series, want := range map[string]float64{
		"fiatless_payouts_without_approval_usd_24h":   1400,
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

// Each money control's changes in the last hour, by action, from the audit log: an older change, an action outside the
// list and a first start's seeded role count nothing, and a control nobody changed reads 0.
func TestTheSecurityChangeGaugeCountsTheLastHoursChangesByAction(t *testing.T) {
	db, _ := evmMoneyNetwork(t)
	for _, row := range []struct{ action, at string }{
		{"coin.rate_sources", "clock_timestamp() - interval '5 minutes'"},
		{"coin.rate_sources", "clock_timestamp() - interval '59 minutes'"},
		{"coin.rate_sources", "clock_timestamp() - interval '61 minutes'"},
		{"admin_console.mcp_connections.access", "clock_timestamp()"},
		{"admin_console.admin_roles.seed", "clock_timestamp()"},
		{"webhook_endpoint.test", "clock_timestamp()"},
	} {
		mustSeed(t, db, `
			INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, occurred_at)
			VALUES (gen_random_uuid(), 'admin_user', 'owner@example.test', ?, 'test', 'x', `+row.at+`)`, row.action)
	}
	rendered := renderAsRuntime(t, db, nil)
	for action, want := range map[string]float64{
		"coin.rate_sources": 2, "admin_console.mcp_connections.access": 1, "payout_approval.configured": 0,
	} {
		requireGauge(t, rendered, `fiatless_security_changes_last_hour{action="`+action+`"}`, want, 0)
	}
	for _, unlisted := range []string{"admin_console.admin_roles.seed", "webhook_endpoint.test"} {
		if strings.Contains(rendered, `action="`+unlisted+`"`) {
			t.Fatalf("%s is no security change but has a series", unlisted)
		}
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
