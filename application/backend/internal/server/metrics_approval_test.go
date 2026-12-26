package server

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// What the payout approval alerts read: the last 24 hours' payouts that left without a person, what people approved
// today and who approved most, as the runtime reads them. The sweep and the gas top-up beside them change none of it.
func TestThePayoutApprovalGaugesReadMerchantPayoutsAlone(t *testing.T) {
	db, n := evmMoneyNetwork(t)
	payout := func(usd string, reason, approvedBy any) {
		t.Helper()
		status := "queued"
		if reason != nil && approvedBy == nil {
			status = "needs_approval"
		}
		mustSeed(t, db, `
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, amount, destination_type, destination_address, fee_policy,
				status, next_attempt_at, requested_by, external_id, usd_value, approval_reason, approved_by, approved_at)
			SELECT ?, ?, asset.id, 1, 'address', '0x00000000000000000000000000000000000000d4', 'normal', ?,
			       CASE WHEN ? = 'queued' THEN now() END, 'approval gauges', gen_random_uuid()::text, ?::numeric, ?,
			       ?::text, CASE WHEN ?::text IS NOT NULL THEN clock_timestamp() END
			  FROM chain_assets AS asset WHERE asset.id = ?`,
			uuid.New(), n.blockchainID, status, status, usd, reason, approvedBy, approvedBy, n.assetID)
	}
	const held = "over the 10,000 USD hourly limit (12,000 USD in the last hour)"
	payout("300", nil, nil)
	payout("700", nil, nil)
	payout("5000", held, nil)
	payout("2000", held, "alice@example.com")
	payout("1000", held, "alice@example.com")
	payout("500", held, "bob@example.com")
	n.sweep(t, n.depositWallet(t), "queued", 0, 0, "", "")
	n.gasTopUp(t, n.depositWallet(t), "queued", 0, 0)
	// The daily limit's window: a payout 23 hours and 59 minutes old counts, one 24 hours and a minute old does not.
	for age, usd := range map[string]string{"23 hours 59 minutes": "400", "24 hours 1 minute": "9000"} {
		mustSeed(t, db, `
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, amount, destination_type, destination_address, fee_policy,
				status, next_attempt_at, requested_by, external_id, usd_value, created_at, updated_at)
			VALUES (?, ?, ?, 1, 'address', '0x00000000000000000000000000000000000000f6', 'normal', 'queued', now(),
			        'approval gauges', gen_random_uuid()::text, ?::numeric, now() - ?::interval, now() - ?::interval)`,
			uuid.New(), n.blockchainID, n.assetID, usd, age, age)
	}

	rendered := renderAsRuntime(t, db, nil)
	for series, want := range map[string]float64{
		"fiatless_payouts_without_approval_usd_24h":   1400,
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

// Every scrape sums the last day's payouts and those that wait for a person: behind 3,000 older ones it reads those alone.
func TestTheApprovalGaugesReadTheLastDaysPayoutsAlone(t *testing.T) {
	const older, recent = 3000, 50
	db, n := evmMoneyNetwork(t)
	mustSeed(t, db, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, amount, destination_type, destination_address, fee_policy, status,
			next_attempt_at, requested_by, external_id, usd_value, created_at, updated_at)
		SELECT gen_random_uuid(), ?, ?, 1, 'address', '0x00000000000000000000000000000000000000d4', 'normal', 'queued',
		       now(), 'approval gauges', 'scale-' || g, 1, at, at
		  FROM generate_series(1, ?::int) AS g,
		       LATERAL (SELECT now() - make_interval(mins => g) - CASE WHEN g > ? THEN interval '2 days' ELSE '0' END) AS made (at)`,
		n.blockchainID, n.assetID, older+recent, recent)
	mustSeed(t, db, `ANALYZE withdrawals`)
	for statement, want := range map[string]int64{payoutApprovalMetricsSQL: 3 * recent, payoutsAwaitingApprovalSQL: 10} {
		if err := db.Transaction(func(tx *gorm.DB) error {
			before := testutil.RowsRead(t, tx, "withdrawals")
			if err := tx.Raw(statement).Scan(&map[string]any{}).Error; err != nil {
				return err
			}
			if read := testutil.RowsRead(t, tx, "withdrawals") - before; read > want {
				t.Errorf("%s\nread %d payouts and index entries of %d, want at most %d", statement, read, older+recent, want)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}
