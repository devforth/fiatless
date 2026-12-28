package server

import (
	"context"
	"fmt"

	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"
)

// The payout approval alerts' inputs (application/deploy/alert-rules.yml): a merchant's payouts and the held payments it
// sent to an address, which share the limits, never a sweep to the treasury or a gas top-up. "Without approval" is a
// payout the approval never held (approval_reason IS NULL), or a held payment no person let through. now() bounds
// the read by idx_withdrawals_listing: the day's payouts, never every payout. The USD sum spans the daily limit's own
// window, the last 24 hours.
const payoutApprovalMetricsSQL = `
	SELECT (SELECT COALESCE(sum(payout.usd_value), 0) FROM withdrawals AS payout
	         WHERE payout.kind = 'payout' AND payout.approval_reason IS NULL
	           AND payout.created_at > now() - interval '24 hours')
	     + (SELECT COALESCE(sum(hold.usd_value), 0) FROM payment_holds AS hold
	         WHERE hold.destination_address IS NOT NULL AND hold.status IN ('sending', 'returned')
	           AND hold.approved_by IS NULL AND hold.answered_at > now() - interval '24 hours')`

// What operators approved, held payments they sent to an address among them: by idx_withdrawals_approved, which holds
// approved payouts alone, and idx_payment_holds_sent.
const payoutApprovalsSQL = `
	SELECT (SELECT COALESCE(sum(payout.usd_value), 0) FROM withdrawals AS payout
	         WHERE payout.kind = 'payout' AND payout.approved_at >= date_trunc('day', now(), 'UTC'))
	     + (SELECT COALESCE(sum(hold.usd_value), 0) FROM payment_holds AS hold
	         WHERE hold.destination_address IS NOT NULL AND hold.approved_by IS NOT NULL
	           AND hold.answered_at >= date_trunc('day', now(), 'UTC')) AS approved_usd_today,
	       (SELECT COALESCE(max(per_person.approvals), 0) FROM (
	            SELECT count(*) AS approvals FROM (
	                SELECT payout.approved_by FROM withdrawals AS payout
	                 WHERE payout.kind = 'payout' AND payout.approved_at > now() - interval '10 minutes'
	                UNION ALL
	                SELECT hold.approved_by FROM payment_holds AS hold
	                 WHERE hold.destination_address IS NOT NULL AND hold.approved_by IS NOT NULL
	                   AND hold.answered_at > now() - interval '10 minutes') AS recent
	             GROUP BY recent.approved_by) AS per_person) AS most_by_one_person`

// The payouts and held payments waiting for an operator's approval and the oldest one's wait: by
// idx_withdrawals_needs_approval and idx_payment_holds_sent, which hold those alone, or those and the holds ever sent.
const payoutsAwaitingApprovalSQL = `
	SELECT count(*) AS waiting,
	       COALESCE(EXTRACT(EPOCH FROM clock_timestamp() - min(asked.since)), 0) AS oldest_seconds
	  FROM (SELECT payout.created_at AS since FROM withdrawals AS payout
	         WHERE payout.kind = 'payout' AND payout.status = 'needs_approval'
	        UNION ALL
	        SELECT held.answered_at FROM (SELECT hold.answered_at, hold.chain_transaction_id FROM payment_holds AS hold
	                WHERE hold.destination_address IS NOT NULL AND hold.status = 'needs_approval' OFFSET 0) AS held` +
	sqlfrag.HeldPaymentStands + `) AS asked`

// The audit actions that change what holds money back: the approval and its limits, price sources, webhook endpoints,
// accounts and roles, an AI client's access, and confirmation and fee policy. A first start's account and seeded roles
// are not changes.
var securityChangeActions = []string{
	"payout_approval.configured",
	"coin.create", "coin.rate_sources", "rate_source.configure",
	"webhook_endpoint.register", "webhook_endpoint.update", "webhook_endpoint.disable", "webhook_endpoint.rotate_secret",
	"admin_console.admin_users.create", "admin_console.admin_users.edit", "admin_console.admin_users.delete",
	"admin_console.admin_users.twofa_reset",
	"admin_console.admin_roles.create", "admin_console.admin_roles.edit", "admin_console.admin_roles.delete",
	"admin_console.mcp_connections.access",
	"confirmation_policy.configure", "fee_policy.configure",
}

// The last hour's rows alone, by idx_audit_events_time: one a long transaction committed late still counts.
const securityChangesSQL = `
	SELECT audit.action, count(*) AS changes FROM audit_events AS audit
	 WHERE audit.occurred_at > clock_timestamp() - interval '1 hour' AND audit.action IN ?
	 GROUP BY audit.action`

func (c *metricsCollector) collectSecurityChanges(ctx context.Context) ([]metricsSample, error) {
	var rows []struct {
		Action  string  `gorm:"column:action"`
		Changes float64 `gorm:"column:changes"`
	}
	if err := c.db.WithContext(ctx).Raw(securityChangesSQL, securityChangeActions).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("read the last hour's security changes: %w", err)
	}
	changes := make(map[string]float64, len(rows))
	for _, row := range rows {
		changes[row.Action] = row.Changes
	}
	samples := make([]metricsSample, 0, len(securityChangeActions))
	for _, action := range securityChangeActions {
		samples = append(samples, metricsSample{
			name: "fiatless_security_changes_last_hour", kind: "gauge", value: changes[action],
			labels: map[string]string{"action": action},
			help: "Audit events of this action in the last hour: a change to the payout approval or its limits, a " +
				"price source, a webhook endpoint, an account or role, an AI client's access, or a confirmation or " +
				"fee policy.",
		})
	}
	return samples, nil
}

func (c *metricsCollector) collectPayoutApproval(ctx context.Context) ([]metricsSample, error) {
	var autoUSD24h float64
	if err := c.db.WithContext(ctx).Raw(payoutApprovalMetricsSQL).Scan(&autoUSD24h).Error; err != nil {
		return nil, fmt.Errorf("read the day's payouts for the approval alerts: %w", err)
	}
	var approved struct {
		USDToday        float64 `gorm:"column:approved_usd_today"`
		MostByOnePerson float64 `gorm:"column:most_by_one_person"`
	}
	if err := c.db.WithContext(ctx).Raw(payoutApprovalsSQL).Scan(&approved).Error; err != nil {
		return nil, fmt.Errorf("read today's payout approvals: %w", err)
	}
	var dayLimit float64
	if err := c.db.WithContext(ctx).Raw(`SELECT install_day_usd FROM payout_approval_settings`).
		Scan(&dayLimit).Error; err != nil {
		return nil, fmt.Errorf("read the daily payout limit: %w", err)
	}
	var awaiting struct {
		Waiting       float64 `gorm:"column:waiting"`
		OldestSeconds float64 `gorm:"column:oldest_seconds"`
	}
	if err := c.db.WithContext(ctx).Raw(payoutsAwaitingApprovalSQL).Scan(&awaiting).Error; err != nil {
		return nil, fmt.Errorf("read the payouts waiting for approval: %w", err)
	}
	return []metricsSample{{
		name: "fiatless_payouts_without_approval_usd_24h", kind: "gauge", value: autoUSD24h,
		help: "USD of the payouts created in the last 24 hours that the approval never held, held payments sent to an " +
			"address among them, at the rates they were created with, USDT and USDC at 1 USD; another coin's payout " +
			"with no fresh rate counts nothing.",
	}, {
		name: "fiatless_payouts_approved_usd_today", kind: "gauge", value: approved.USDToday,
		help: "USD of the payouts operators approved since 00:00 UTC, and of the held payments they sent to an address, at " +
			"the rates they were created or sent with.",
	}, {
		name: "fiatless_payout_approvals_by_one_person_10m", kind: "gauge", value: approved.MostByOnePerson,
		help: "The most payouts one console user approved in the last 10 minutes, held payments they sent to an address " +
			"among them.",
	}, {
		name: "fiatless_payout_daily_limit_usd", kind: "gauge", value: dayLimit,
		help: "The install's daily payout limit in USD: what 24 hours' payouts may total without approval under Auto.",
	}, {
		name: "fiatless_payouts_awaiting_approval", kind: "gauge", value: awaiting.Waiting,
		help: "Payouts, and held payments to be sent to an address, waiting for an operator's approval.",
	}, {
		name: "fiatless_payout_approval_oldest_wait_seconds", kind: "gauge", value: awaiting.OldestSeconds,
		help: "How long the oldest payout waiting for approval has waited since it was requested; 0 when none waits.",
	}}, nil
}
