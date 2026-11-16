package server

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"fiatless/internal/applog"
	"fiatless/internal/sqlfrag"
)

// Money that should be moving and is not: one query per gauge, each over ranges an index bounds.

// Bounds the scan: a deposit unswept for longer than this drops out of the gauge and stops paging.
const unsweptCreditWindow = "7 days"

// The unswept read grows with the window's deposits and coins, so it runs beside the scrape on a budget of its own: a
// scrape serves the newest read, starts the next once it is unsweptRefresh old, and fails as an unreadable gauge does
// once no read has finished for unsweptStale.
const (
	unsweptRefresh = 30 * time.Second
	unsweptBudget  = 2 * time.Minute
	unsweptStale   = 10 * time.Minute
)

type unsweptRow struct {
	NetworkID string  `gorm:"column:network_id"`
	AssetID   string  `gorm:"column:asset_id"`
	Seconds   float64 `gorm:"column:seconds"`
}

type unsweptReads struct {
	mu   sync.Mutex
	rows []unsweptRow
	// When rows were read; zero before the first read finishes.
	at time.Time
	// Open while a read runs.
	running chan struct{}
	err     error
}

// The newest read, aged to now. The first waits for its read, up to the scrape's deadline.
func (c *metricsCollector) unsweptDeposits(ctx context.Context) ([]unsweptRow, error) {
	reads := &c.unswept
	reads.mu.Lock()
	if reads.running == nil && c.now().Sub(reads.at) >= unsweptRefresh {
		reads.running = make(chan struct{})
		go c.readUnswept(reads.running)
	}
	running, first := reads.running, reads.at.IsZero()
	reads.mu.Unlock()
	if first && running != nil {
		select {
		case <-running:
		case <-ctx.Done():
			return nil, fmt.Errorf("collect unswept deposits: the first read has not finished: %w", ctx.Err())
		}
	}
	reads.mu.Lock()
	defer reads.mu.Unlock()
	age := c.now().Sub(reads.at)
	if reads.at.IsZero() || age > unsweptStale {
		return nil, fmt.Errorf("collect unswept deposits: no read has finished in %s: %v", unsweptStale, reads.err)
	}
	rows := make([]unsweptRow, len(reads.rows))
	for index, row := range reads.rows {
		row.Seconds += age.Seconds()
		rows[index] = row
	}
	return rows, nil
}

func (c *metricsCollector) readUnswept(running chan struct{}) {
	defer close(running)
	ctx, cancel := context.WithTimeout(context.Background(), unsweptBudget)
	defer cancel()
	var rows []unsweptRow
	err := c.db.WithContext(ctx).Raw(fmt.Sprintf(unsweptDepositsQuery, metricsMaxSeries)).Scan(&rows).Error
	if err != nil {
		applog.L().Error("the unswept deposits read failed; scrapes serve the previous read until it is stale",
			"stale_after", unsweptStale.String(), "error", err)
	}
	c.unswept.mu.Lock()
	defer c.unswept.mu.Unlock()
	if err == nil {
		c.unswept.rows, c.unswept.at = rows, c.now()
	}
	c.unswept.err, c.unswept.running = err, nil
}

// A credit is handled once a sweep enrolled after it confirmed settled, unless the chain failed it, or found the wallet
// below its policy: unswept_deposit_credits (migration 138) keeps the ones that are not, so each asset's oldest is read by
// index. Bitcoin, which has no sweep policies, follows as its own arm.
const unsweptDepositsQuery = `
SELECT policy.blockchain_id::text AS network_id, policy.chain_asset_id::text AS asset_id,
       extract(epoch FROM clock_timestamp() - oldest.confirmed_at) AS seconds
  FROM chain_sweep_policies AS policy
 CROSS JOIN LATERAL (
      SELECT credit.confirmed_at FROM unswept_deposit_credits AS credit
       -- now(), not clock_timestamp(): a volatile bound cannot be an index condition.
       WHERE credit.chain_asset_id = policy.chain_asset_id
         AND credit.credited_at > now() - interval '` + unsweptCreditWindow + `'
       ORDER BY credit.confirmed_at
       LIMIT 1) AS oldest
UNION ALL` + sqlfrag.BitcoinUnsweptDeposits + `
 LIMIT %d`

// On chain means in a block; any transaction the payout signed counts, as Bitcoin versions spend the same coins.
const unlandedPayoutsQuery = `
SELECT withdrawal.blockchain_id::text AS network_id,
       extract(epoch FROM clock_timestamp() - min(withdrawal.broadcast_at)) AS seconds
  FROM withdrawals AS withdrawal
 WHERE withdrawal.status IN ('broadcast', 'confirming')
   AND NOT EXISTS (
       SELECT 1 FROM chain_transactions AS landed
        WHERE landed.blockchain_id = withdrawal.blockchain_id AND landed.tx_hash = withdrawal.tx_hash
          AND landed.inclusion_position IS NOT NULL)
   AND NOT EXISTS (
       SELECT 1
         FROM signed_transaction_intents AS intent
         JOIN chain_transactions AS landed
           ON landed.blockchain_id = intent.blockchain_id AND landed.tx_hash = intent.tx_hash
        WHERE intent.withdrawal_id = withdrawal.id AND landed.inclusion_position IS NOT NULL)
 GROUP BY withdrawal.blockchain_id
 LIMIT %d`

// The payout lane refreshes a drift on every tick it holds payouts back; an older one says nothing waits on it.
const treasuryNonceDriftQuery = `
SELECT blockchain_id::text AS network_id, pending_nonce::float8 AS pending_nonce
  FROM evm_treasury_nonce_drifts
 WHERE observed_at > clock_timestamp() - interval '15 minutes'
 ORDER BY blockchain_id
 LIMIT %d`

// Per network: the oldest work a lane owes, and the newest work it finished.
var stalledLanes = []struct {
	lane, waiting, progressed string
}{
	{
		lane: "payouts",
		waiting: `SELECT min(created_at) FROM withdrawals WHERE blockchain_id = network.id
		             AND status IN ('queued', 'signing', 'broadcast', 'confirming')`,
		progressed: `SELECT max(completed_at) FROM withdrawals WHERE blockchain_id = network.id
		                AND completed_at IS NOT NULL`,
	},
	{
		lane: "confirmations",
		waiting: `SELECT min(created_at) FROM chain_transactions WHERE blockchain_id = network.id
		             AND state IN ('detected', 'confirming') AND inclusion_position IS NOT NULL`,
		// confirmed_at, not updated_at: a late fee or receipt rewrites a confirmed row.
		progressed: `SELECT max(confirmed_at) FROM chain_transactions WHERE blockchain_id = network.id
		                AND state = 'confirmed'`,
	},
	{
		lane: "sweeps",
		waiting: `SELECT min(created_at) FROM evm_sweep_items WHERE blockchain_id = network.id
		             AND status IN ('queued', 'reserved')`,
		// A settled item is immutable, so its updated_at is when it settled.
		progressed: `SELECT max(updated_at) FROM evm_sweep_items WHERE blockchain_id = network.id
		                AND status = 'settled'`,
	},
	{
		lane: "history",
		waiting: `SELECT min(created_at) FROM history_backfill_jobs WHERE blockchain_id = network.id
		             AND job_protocol = 1 AND status IN ('pending', 'retry')`,
		progressed: `SELECT max(completed_at) FROM history_backfill_jobs WHERE blockchain_id = network.id
		                AND status = 'completed'`,
	},
	{
		lane: "allocations",
		waiting: `SELECT min(created_at) FROM deposit_wallets WHERE blockchain_id = network.id
		             AND status IN ('queued', 'allocating')`,
		progressed: `SELECT max(completed_at) FROM deposit_wallets WHERE blockchain_id = network.id
		                AND status = 'active'`,
	},
}

var stalledLanesQuery = func() string {
	arms := make([]string, 0, len(stalledLanes))
	for _, lane := range stalledLanes {
		arms = append(arms, fmt.Sprintf(`
SELECT '%s' AS lane, network.id::text AS network_id,
       extract(epoch FROM clock_timestamp() - greatest(waiting.at, progressed.at)) AS seconds
  FROM blockchains AS network
  CROSS JOIN LATERAL (%s) AS waiting(at)
  CROSS JOIN LATERAL (%s) AS progressed(at)
 WHERE waiting.at IS NOT NULL`, lane.lane, lane.waiting, lane.progressed))
	}
	return strings.Join(arms, "\nUNION ALL") + "\nLIMIT %d"
}()

func (c *metricsCollector) collectMoneyNotMoving(ctx context.Context) ([]metricsSample, error) {
	unswept, err := c.unsweptDeposits(ctx)
	if err != nil {
		return nil, err
	}
	var unlanded []struct {
		NetworkID string  `gorm:"column:network_id"`
		Seconds   float64 `gorm:"column:seconds"`
	}
	if err := c.db.WithContext(ctx).Raw(fmt.Sprintf(unlandedPayoutsQuery, metricsMaxSeries)).
		Scan(&unlanded).Error; err != nil {
		return nil, fmt.Errorf("collect unlanded payouts: %w", err)
	}
	var stalled []struct {
		Lane      string  `gorm:"column:lane"`
		NetworkID string  `gorm:"column:network_id"`
		Seconds   float64 `gorm:"column:seconds"`
	}
	if err := c.db.WithContext(ctx).Raw(fmt.Sprintf(stalledLanesQuery, metricsMaxSeries)).
		Scan(&stalled).Error; err != nil {
		return nil, fmt.Errorf("collect stalled lanes: %w", err)
	}
	var drifts []struct {
		NetworkID    string  `gorm:"column:network_id"`
		PendingNonce float64 `gorm:"column:pending_nonce"`
	}
	if err := c.db.WithContext(ctx).Raw(fmt.Sprintf(treasuryNonceDriftQuery, metricsMaxSeries)).
		Scan(&drifts).Error; err != nil {
		return nil, fmt.Errorf("collect treasury nonce drifts: %w", err)
	}
	var unfunded []struct {
		NetworkID string  `gorm:"column:network_id"`
		Items     float64 `gorm:"column:items"`
	}
	if err := c.db.WithContext(ctx).Raw(sqlfrag.SweepsWaitingForNativeFunds+"\n LIMIT ?", metricsMaxSeries).
		Scan(&unfunded).Error; err != nil {
		return nil, fmt.Errorf("collect sweeps waiting for native funds: %w", err)
	}

	samples := make([]metricsSample, 0, len(unswept)+len(unlanded)+len(stalled)+len(drifts)+len(unfunded))
	for _, row := range unfunded {
		samples = append(samples, metricsSample{
			name: "fiatless_sweeps_waiting_for_native_funds", kind: "gauge",
			help: "Queued sweeps whose fee hold the project's native balance on the network cannot cover; they " +
				"wait, spending no attempt, until the treasury is funded and counted.",
			labels: map[string]string{"network_id": row.NetworkID}, value: row.Items,
		})
	}
	for _, row := range drifts {
		samples = append(samples, metricsSample{
			name: "fiatless_evm_treasury_nonce_drift", kind: "gauge",
			help: "The treasury nonce the gateway did not allocate, by network: the node's pending count, or on the " +
				"cursor path (a count at or below the gateway's next nonce) the account nonce the confirmed block " +
				"shows above that next nonce; while present, the network's payouts wait unclaimed and its sweeps' " +
				"gas top-ups are not signed.",
			labels: map[string]string{"network_id": row.NetworkID}, value: row.PendingNonce,
		})
	}
	for _, row := range unswept {
		samples = append(samples, metricsSample{
			name: "fiatless_deposit_unswept_seconds", kind: "gauge",
			help: "Seconds since the oldest confirmed deposit of a swept asset that no sweep has settled or found " +
				"below its policy, or on Bitcoin a deposit coin no consolidation took; only deposits from the last " +
				unsweptCreditWindow + " are read.",
			labels: map[string]string{"network_id": row.NetworkID, "asset_id": row.AssetID},
			value:  row.Seconds,
		})
	}
	for _, row := range unlanded {
		samples = append(samples, metricsSample{
			name: "fiatless_withdrawal_unlanded_seconds", kind: "gauge",
			help: "Seconds since the oldest broadcast or confirming payout whose transaction is not on chain " +
				"was broadcast.",
			labels: map[string]string{"network_id": row.NetworkID}, value: row.Seconds,
		})
	}
	for _, row := range stalled {
		samples = append(samples, metricsSample{
			name: "fiatless_lane_stalled_seconds", kind: "gauge",
			help:   "Seconds a lane has owed work on a network without finishing any; absent while it owes nothing.",
			labels: map[string]string{"lane": row.Lane, "network_id": row.NetworkID}, value: row.Seconds,
		})
	}
	return samples, nil
}
