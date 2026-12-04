package server

import (
	"context"
	"fmt"
)

// The payout approval alerts' inputs (docs/runbooks/lane-backlog-alerts.yml): a merchant's payouts alone, never a
// sweep or a gas top-up. "Without approval" is a payout the approval never held (approval_reason IS NULL). now() bounds
// the read by idx_withdrawals_listing: the day's payouts, never every payout.
const payoutApprovalMetricsSQL = `
	SELECT COALESCE(sum(payout.usd_value) FILTER (
	           WHERE payout.approval_reason IS NULL AND payout.created_at >= date_trunc('day', now(), 'UTC')), 0)
	           AS auto_usd_today,
	       count(*) FILTER (WHERE payout.approval_reason IS NULL AND payout.created_at > now() - interval '1 hour')
	           AS auto_last_hour,
	       count(DISTINCT payout.destination_address) FILTER (
	           WHERE payout.created_at >= date_trunc('day', now(), 'UTC')) AS destinations_today
	  FROM withdrawals AS payout
	 WHERE payout.kind = 'payout' AND payout.created_at > now() - interval '24 hours'`

// What operators approved: by idx_withdrawals_approved, which holds approved payouts alone.
const payoutApprovalsSQL = `
	SELECT (SELECT COALESCE(sum(payout.usd_value), 0) FROM withdrawals AS payout
	         WHERE payout.kind = 'payout' AND payout.approved_at >= date_trunc('day', now(), 'UTC'))
	           AS approved_usd_today,
	       (SELECT COALESCE(max(per_person.approvals), 0) FROM (
	            SELECT count(*) AS approvals FROM withdrawals AS recent
	             WHERE recent.kind = 'payout' AND recent.approved_at > now() - interval '10 minutes'
	             GROUP BY recent.approved_by) AS per_person) AS most_by_one_person`

// The payouts waiting for an operator's approval and the oldest one's wait: by idx_withdrawals_needs_approval, which
// holds those alone.
const payoutsAwaitingApprovalSQL = `
	SELECT count(*) AS waiting,
	       COALESCE(EXTRACT(EPOCH FROM clock_timestamp() - min(payout.created_at)), 0) AS oldest_seconds
	  FROM withdrawals AS payout
	 WHERE payout.kind = 'payout' AND payout.status = 'needs_approval'`

func (c *metricsCollector) collectPayoutApproval(ctx context.Context) ([]metricsSample, error) {
	var sent struct {
		AutoUSDToday      float64 `gorm:"column:auto_usd_today"`
		AutoLastHour      float64 `gorm:"column:auto_last_hour"`
		DestinationsToday float64 `gorm:"column:destinations_today"`
	}
	if err := c.db.WithContext(ctx).Raw(payoutApprovalMetricsSQL).Scan(&sent).Error; err != nil {
		return nil, fmt.Errorf("read today's payouts for the approval alerts: %w", err)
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
		name: "fiatless_payouts_without_approval_usd_today", kind: "gauge", value: sent.AutoUSDToday,
		help: "USD of the payouts created since 00:00 UTC that the approval never held, at the rates they were " +
			"created with; a payout with no fresh rate counts nothing.",
	}, {
		name: "fiatless_payouts_without_approval_last_hour", kind: "gauge", value: sent.AutoLastHour,
		help: "Payouts created in the last hour that the approval never held.",
	}, {
		name: "fiatless_payout_destinations_today", kind: "gauge", value: sent.DestinationsToday,
		help: "Distinct destination addresses of the payouts created since 00:00 UTC.",
	}, {
		name: "fiatless_payouts_approved_usd_today", kind: "gauge", value: approved.USDToday,
		help: "USD of the payouts operators approved since 00:00 UTC, at the rates they were created with.",
	}, {
		name: "fiatless_payout_approvals_by_one_person_10m", kind: "gauge", value: approved.MostByOnePerson,
		help: "The most payouts one console user approved in the last 10 minutes.",
	}, {
		name: "fiatless_payout_daily_limit_usd", kind: "gauge", value: dayLimit,
		help: "The install's daily payout limit in USD: what a day's payouts may total without approval under Auto.",
	}, {
		name: "fiatless_payouts_awaiting_approval", kind: "gauge", value: awaiting.Waiting,
		help: "Payouts waiting for an operator's approval.",
	}, {
		name: "fiatless_payout_approval_oldest_wait_seconds", kind: "gauge", value: awaiting.OldestSeconds,
		help: "How long the oldest payout waiting for approval has waited since it was requested; 0 when none waits.",
	}}, nil
}
