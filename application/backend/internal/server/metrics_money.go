package server

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/applog"
	"github.com/devforth/fiatless/application/backend/internal/depositrecon"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"

	"github.com/google/uuid"
)

// The kept totals the spend guards, Home and the treasury page read, each compared with the history it sums, as the
// runbook's checks compare them, a network per statement: rows that differ mean something wrote past the triggers.
const (
	keptTotalsRefresh = 15 * time.Minute
	// Per network and check; a check that runs out leaves the pass incomplete, and its age says so.
	keptTotalsBudget = 2 * time.Minute
)

var keptTotalsChecks = []struct{ kept, sql string }{
	{"ledger_account_balances", `
SELECT count(*) FROM ledger_accounts AS account
  LEFT JOIN ledger_account_balances AS balance ON balance.ledger_account_id = account.id
 CROSS JOIN LATERAL (
       SELECT sum(CASE posting.direction WHEN 'credit' THEN posting.amount ELSE -posting.amount END) AS total
         FROM ledger_postings AS posting WHERE posting.ledger_account_id = account.id) AS posted
 WHERE account.blockchain_id = @network AND COALESCE(balance.posted, 0) <> COALESCE(posted.total, 0)`},
	{"chain_address_balances", `
SELECT count(*)
  FROM (SELECT effect.chain_asset_id, effect.address, sum(effect.amount) AS confirmed
          FROM chain_effects AS effect
          JOIN chain_events AS event ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
         WHERE effect.blockchain_id = @network AND effect.kind IN ('balance_delta', 'fee')
           AND event.status = 'canonical' AND event.finality IN ('confirmed', 'finalized')
           AND event.block_position IS NOT NULL
         GROUP BY 1, 2) AS summed
  FULL JOIN (SELECT chain_asset_id, address, confirmed_amount FROM chain_address_balances
              WHERE blockchain_id = @network) AS kept USING (chain_asset_id, address)
 WHERE COALESCE(kept.confirmed_amount, 0) <> COALESCE(summed.confirmed, 0)`},
	{"treasury_posted_balances", `
SELECT count(*)
  FROM treasury_posted_sums(@network) AS summed
  FULL JOIN (SELECT chain_asset_id, posted FROM treasury_posted_balances
              WHERE blockchain_id = @network) AS kept USING (chain_asset_id)
 WHERE COALESCE(kept.posted, 0) <> COALESCE(summed.posted, 0)`},
	{"unsettled_payout_landings", `
WITH history AS (
    SELECT intent.id, intent.withdrawal_id, landed.id AS chain_transaction_id
      FROM signed_transaction_intents AS intent
      JOIN withdrawals AS payout ON payout.id = intent.withdrawal_id AND payout.kind = 'payout'
      JOIN chain_transactions AS landed ON landed.blockchain_id = intent.blockchain_id AND landed.tx_hash = intent.tx_hash
     WHERE intent.blockchain_id = @network AND NOT EXISTS (
           SELECT 1 FROM ledger_postings AS settled
            WHERE settled.withdrawal_id = intent.withdrawal_id AND settled.source_type = 'withdrawal_settlement')
)
SELECT count(*)
  FROM history
  FULL JOIN (SELECT * FROM unsettled_payout_landings WHERE blockchain_id = @network) AS kept
    ON kept.signed_transaction_intent_id = history.id
 WHERE (history.id, history.withdrawal_id, history.chain_transaction_id)
       IS DISTINCT FROM (kept.signed_transaction_intent_id, kept.withdrawal_id, kept.chain_transaction_id)`},
	{"unlinked_sweep_landings", `
WITH history AS (
    SELECT landed.id
      FROM bitcoin_sweep_intents AS intent
      JOIN chain_transactions AS landed ON landed.blockchain_id = intent.blockchain_id AND landed.tx_hash = intent.txid
     WHERE intent.blockchain_id = @network AND NOT EXISTS (
           SELECT 1 FROM bitcoin_sweep_transaction_links AS link WHERE link.chain_transaction_id = landed.id)
    UNION
    SELECT landed.id
      FROM signed_transaction_intents AS intent
      JOIN withdrawals AS moved ON moved.id = intent.withdrawal_id AND moved.kind <> 'payout'
      JOIN chain_transactions AS landed ON landed.blockchain_id = intent.blockchain_id AND landed.tx_hash = intent.tx_hash
     WHERE intent.blockchain_id = @network AND NOT EXISTS (
           SELECT 1 FROM ledger_chain_transaction_roles AS visible
            WHERE visible.chain_transaction_id = landed.id AND visible.role = 'sweep')
)
SELECT count(*)
  FROM history
  FULL JOIN (SELECT chain_transaction_id FROM unlinked_sweep_landings WHERE blockchain_id = @network) AS kept
    ON kept.chain_transaction_id = history.id
 WHERE history.id IS NULL OR kept.chain_transaction_id IS NULL`},
	// Each effect's wallet of ours by address and its event by key, read as recount_wallet_movements reads them.
	{"wallet_movements", `
WITH summed AS (
    SELECT ours.id AS wallet_id, effect.chain_asset_id, event.chain_transaction_id,
           COALESCE(sum(effect.amount) FILTER (WHERE event.status <> 'orphaned'), 0) AS amount,
           max(event.event_time) AS event_time, max(event.block_position) AS block_position
      FROM chain_effects AS effect
     CROSS JOIN LATERAL (
           SELECT ours.id
             FROM (SELECT ours.id, ours.address, ours.meta_id FROM wallets AS ours
                    WHERE ours.address = effect.address OR lower(ours.address) = effect.address
                   OFFSET 0) AS ours
             JOIN wallet_meta AS meta ON meta.id = ours.meta_id
             JOIN chain_runtime_identities AS runtime ON runtime.blockchain_id = meta.blockchain_id
            WHERE meta.blockchain_id = effect.blockchain_id
              AND effect_address_spelling(runtime.namespace, ours.address) = effect.address
           OFFSET 0) AS ours
     CROSS JOIN LATERAL (
           SELECT event.chain_transaction_id, event.status, event.event_time, event.block_position
             FROM chain_events AS event WHERE event.id = effect.event_id
           OFFSET 0) AS event
     WHERE effect.blockchain_id = @network AND effect.kind IN ('balance_delta', 'fee')
       AND event.chain_transaction_id IS NOT NULL
     GROUP BY 1, 2, 3
)
SELECT count(*)
  FROM summed
  FULL JOIN (SELECT * FROM wallet_movements WHERE blockchain_id = @network) AS kept
    ON kept.wallet_id = summed.wallet_id AND kept.chain_asset_id = summed.chain_asset_id
   AND kept.chain_transaction_id = summed.chain_transaction_id
 WHERE (summed.wallet_id, summed.amount::text, summed.event_time, summed.block_position)
       IS DISTINCT FROM (kept.wallet_id, kept.amount::text, kept.event_time, kept.block_position)`},
	// A list date, not a money total: the Wallets list's sort, which no gate reads, so its drift is a ticket of its own.
	{"wallet_activity", `
SELECT count(*)
  FROM (SELECT movement.wallet_id,
               max(movement.event_time) FILTER (WHERE chain_tx.state <> 'reverted') AS last_activity_at
          FROM wallet_movements AS movement
          JOIN chain_transactions AS chain_tx ON chain_tx.id = movement.chain_transaction_id
         WHERE movement.blockchain_id = @network
         GROUP BY 1) AS summed
  FULL JOIN (SELECT wallet_id, last_activity_at FROM wallet_activity WHERE blockchain_id = @network) AS kept
    ON kept.wallet_id = summed.wallet_id
 WHERE summed.last_activity_at IS DISTINCT FROM kept.last_activity_at`},
	// Only the exact direction: a credit a sweep's planning could not see yet may stay kept after its verdict. Each
	// credit's event and transaction by its id alone: on stale statistics a network's index rescanned it per credit.
	{"unswept_deposit_credits", `
SELECT count(*)
  FROM chain_effects AS credit
 CROSS JOIN LATERAL (
       SELECT event.chain_transaction_id, event.blockchain_id, event.status, event.finality
         FROM chain_events AS event WHERE event.id = credit.event_id
       OFFSET 0) AS event
 CROSS JOIN LATERAL (
       SELECT chain_tx.confirmed_at, chain_tx.blockchain_id, chain_tx.state
         FROM chain_transactions AS chain_tx WHERE chain_tx.id = event.chain_transaction_id
       OFFSET 0) AS chain_tx
  JOIN deposit_wallets AS deposit ON deposit.wallet_id = credit.wallet_id
 WHERE credit.blockchain_id = @network AND credit.created_at > now() - interval '` + unsweptCreditWindow + `'
   AND credit.wallet_id IS NOT NULL AND credit.kind = 'balance_delta' AND credit.amount > 0
   AND event.blockchain_id = credit.blockchain_id AND event.status = 'canonical'
   AND event.finality IN ('confirmed', 'finalized')
   AND chain_tx.blockchain_id = credit.blockchain_id AND chain_tx.state = 'confirmed'
   AND EXISTS (SELECT 1 FROM chain_sweep_policies AS policy
                WHERE policy.chain_asset_id = credit.chain_asset_id AND policy.enabled)
   AND NOT EXISTS (
       SELECT 1 FROM withdrawals AS sweep
        WHERE sweep.source_wallet_id = deposit.id AND sweep.chain_asset_id = credit.chain_asset_id
          AND sweep.kind = 'sweep' AND sweep.status = 'confirmed' AND sweep.created_at > chain_tx.confirmed_at)
   AND NOT EXISTS (
       SELECT 1 FROM sweep_verdicts AS verdict
        WHERE verdict.deposit_wallet_id = deposit.id AND verdict.chain_asset_id = credit.chain_asset_id
          AND verdict.verdict IN ('zero_balance', 'below_threshold') AND verdict.decided_at > chain_tx.confirmed_at)
   AND NOT EXISTS (SELECT 1 FROM unswept_deposit_credits AS kept WHERE kept.chain_effect_id = credit.id)`},
}

type keptTotalsReads struct {
	mu sync.Mutex
	// The process's collector starts the passes from its scrapes; a test's collector runs one when the test asks, as
	// one started in the background would outlive the connection the test lent it.
	passes bool
	// Rows whose kept value is not its history's, by check and network, from each one's last read.
	drifted map[[2]string]int64
	// When the last pass that read every check of every network finished; zero before the first.
	checked time.Time
	started time.Time
	running bool
}

// The newest drift read, never waited for: the passes run beside the scrape, a slow interval apart.
func (c *metricsCollector) keptTotalsDrift() []metricsSample {
	reads := &c.kept
	reads.mu.Lock()
	defer reads.mu.Unlock()
	if reads.passes && !reads.running && (reads.started.IsZero() || c.now().Sub(reads.started) >= keptTotalsRefresh) {
		reads.running, reads.started = true, c.now()
		go c.checkKeptTotals(context.Background())
	}
	age := -1.0
	if !reads.checked.IsZero() {
		age = c.now().Sub(reads.checked).Seconds()
	}
	samples := []metricsSample{{
		name: "fiatless_kept_totals_checked_seconds", kind: "gauge", value: age,
		help: "Seconds since a pass last compared every kept total of every network with its history; -1 before " +
			"the first pass finishes.",
	}}
	series := make([][2]string, 0, len(reads.drifted))
	for key := range reads.drifted {
		series = append(series, key)
	}
	slices.SortFunc(series, func(a, b [2]string) int { return strings.Compare(a[0]+a[1], b[0]+b[1]) })
	for _, key := range series {
		samples = append(samples, metricsSample{
			name: "fiatless_kept_totals_drifted", kind: "gauge", value: float64(reads.drifted[key]),
			help: "Rows of a kept total that differ from the history they sum, by kept table and network; any is a " +
				"write past the schema's triggers, and the payout gates and Home read the wrong figure (for " +
				"wallet_activity, the Wallets list a wrong date).",
			labels: map[string]string{"kept": key[0], "network_id": key[1]},
		})
	}
	return samples
}

// One pass: every check of every network, each statement on its own budget; a failure keeps that series' last read.
func (c *metricsCollector) checkKeptTotals(ctx context.Context) {
	complete, drifted := false, map[[2]string]int64{}
	defer func() {
		c.kept.mu.Lock()
		defer c.kept.mu.Unlock()
		if len(drifted) > 0 || complete {
			c.kept.drifted = drifted
		}
		if complete {
			c.kept.checked = c.now()
		}
		c.kept.running = false
	}()
	bound := metricsMaxSeries / len(keptTotalsChecks)
	var networks []string
	if err := c.db.WithContext(ctx).Raw(`SELECT id::text FROM blockchains ORDER BY id LIMIT ?`,
		bound+1).Scan(&networks).Error; err != nil {
		applog.L().Error("the kept totals check could not list the networks", "error", err)
		return
	}
	c.kept.mu.Lock()
	previous := c.kept.drifted
	c.kept.mu.Unlock()
	// Past the series bound the rest go unread, so no pass is complete.
	complete = len(networks) <= bound
	if !complete {
		applog.L().Error("the kept totals check reads only the first networks", "networks", bound)
		networks = networks[:bound]
	}
	for _, network := range networks {
		for _, check := range keptTotalsChecks {
			key := [2]string{check.kept, network}
			statement, cancel := context.WithTimeout(ctx, keptTotalsBudget)
			var rows int64
			err := c.db.WithContext(statement).Raw(check.sql, sql.Named("network", network)).Scan(&rows).Error
			cancel()
			if err != nil {
				complete = false
				applog.L().Error("a kept total could not be compared with its history",
					"kept", check.kept, "network_id", network, "error", err)
				if last, read := previous[key]; read {
					drifted[key] = last
				}
				continue
			}
			drifted[key] = rows
		}
	}
}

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
	AutoSweep string  `gorm:"column:auto_sweep"`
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

// The balance check due longest on each network grows with its addresses and the movements at them, so it is read as
// the unswept deposits are: beside the scrape, on the same refresh, budget and staleness.
type oldestDueReads struct {
	mu      sync.Mutex
	waited  map[uuid.UUID]float64
	at      time.Time
	running chan struct{}
	err     error
}

func (c *metricsCollector) oldestDueChecks(ctx context.Context) ([]metricsSample, error) {
	reads := &c.oldestDue
	reads.mu.Lock()
	if reads.running == nil && c.now().Sub(reads.at) >= unsweptRefresh {
		reads.running = make(chan struct{})
		go c.readOldestDue(reads.running)
	}
	running, first := reads.running, reads.at.IsZero()
	reads.mu.Unlock()
	if first && running != nil {
		select {
		case <-running:
		case <-ctx.Done():
			return nil, fmt.Errorf("collect the oldest due balance checks: the first read has not finished: %w",
				ctx.Err())
		}
	}
	reads.mu.Lock()
	defer reads.mu.Unlock()
	age := c.now().Sub(reads.at)
	if reads.at.IsZero() || age > unsweptStale {
		return nil, fmt.Errorf("collect the oldest due balance checks: no read has finished in %s: %v", unsweptStale,
			reads.err)
	}
	networks := slices.SortedFunc(maps.Keys(reads.waited), func(a, b uuid.UUID) int {
		return strings.Compare(a.String(), b.String())
	})
	samples := make([]metricsSample, 0, len(networks))
	for _, network := range networks {
		seconds := reads.waited[network]
		// None due at the read may still be none; one due then has waited since.
		if seconds > 0 {
			seconds += age.Seconds()
		}
		samples = append(samples, metricsSample{
			name: "fiatless_deposit_balance_check_oldest_due_seconds", kind: "gauge", value: seconds,
			help: "Seconds the balance check due longest on the network has waited: a customer address's asset is " +
				"due once its history is walked and the asset accepted, a minute after its first reading, 15 minutes " +
				"after a movement there or a failed read, and a day after any other; 0 when none is due.",
			labels: map[string]string{"network_id": network.String()},
		})
	}
	return samples, nil
}

func (c *metricsCollector) readOldestDue(running chan struct{}) {
	defer close(running)
	ctx, cancel := context.WithTimeout(context.Background(), unsweptBudget)
	defer cancel()
	waited, err := depositrecon.OldestDue(ctx, c.db)
	if err != nil {
		applog.L().Error("the oldest due balance check read failed; scrapes serve the previous read until it is stale",
			"stale_after", unsweptStale.String(), "error", err)
	}
	c.oldestDue.mu.Lock()
	defer c.oldestDue.mu.Unlock()
	if err == nil {
		c.oldestDue.waited, c.oldestDue.at = waited, c.now()
	}
	c.oldestDue.err, c.oldestDue.running = err, nil
}

// A credit is handled once a sweep of its wallet and asset created after it confirmed has confirmed, or the planner later
// found the wallet empty or below its minimum: unswept_deposit_credits keeps the ones that are not, so each
// asset's oldest is read by index. Bitcoin, which has no sweep policies, follows as its own arm.
var unsweptDepositsQuery = `
SELECT policy.blockchain_id::text AS network_id, policy.chain_asset_id::text AS asset_id,
       extract(epoch FROM clock_timestamp() - oldest.confirmed_at) AS seconds,` +
	unsweptAutoSweep("policy.blockchain_id") + `
  FROM chain_sweep_policies AS policy
 CROSS JOIN LATERAL (
      SELECT credit.confirmed_at FROM unswept_deposit_credits AS credit
       -- now(), not clock_timestamp(): a volatile bound cannot be an index condition.
       WHERE credit.chain_asset_id = policy.chain_asset_id
         AND credit.credited_at > now() - interval '` + unsweptCreditWindow + `'
       ORDER BY credit.confirmed_at
       LIMIT 1) AS oldest
UNION ALL
SELECT bitcoin.*,` + unsweptAutoSweep("bitcoin.network_id::uuid") + `
  FROM (` + sqlfrag.BitcoinUnsweptDeposits + `) AS bitcoin
 LIMIT %d`

// Off while a person has the network's Auto sweep off: DepositsNotSwept leaves that network out.
func unsweptAutoSweep(network string) string {
	return `
       CASE WHEN EXISTS (SELECT 1 FROM chain_sweep_switches AS switch
                          WHERE switch.blockchain_id = ` + network + ` AND NOT switch.enabled)
            THEN 'off' ELSE 'on' END AS auto_sweep`
}

// On chain means in a block; any transaction the payout signed counts, as Bitcoin versions spend the same coins.
const unlandedPayoutsQuery = `
SELECT withdrawal.blockchain_id::text AS network_id, withdrawal.kind,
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
 GROUP BY withdrawal.blockchain_id, withdrawal.kind
 LIMIT %d`

// The one query the EVM claim's own test pins (Solana and XRPL gate on the fee they price at the claim, at most this
// ceiling).
var sweepsWaitingForNativeFundsQuery = sqlfrag.SweepsWaitingForNativeFunds + "\n LIMIT %d"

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
		// A merchant's payouts alone: a sweep that finishes is no payout's progress.
		lane: "payouts",
		waiting: `SELECT min(created_at) FROM withdrawals WHERE blockchain_id = network.id AND kind = 'payout'
		             AND status IN ('queued', 'signing', 'broadcast', 'confirming')`,
		progressed: `SELECT max(completed_at) FROM withdrawals WHERE blockchain_id = network.id AND kind = 'payout'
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
		// Sweeps and their gas top-ups; Bitcoin's consolidation runs have their own alerts.
		lane: "sweeps",
		waiting: `SELECT min(created_at) FROM withdrawals WHERE blockchain_id = network.id
		             AND kind IN ('sweep', 'gas_top_up') AND status IN ('queued', 'signing', 'broadcast', 'confirming')`,
		// Each kind by its own index: a network's finished internal moves are never pruned.
		progressed: `SELECT greatest(
		                 (SELECT max(completed_at) FROM withdrawals WHERE blockchain_id = network.id
		                     AND kind = 'sweep' AND completed_at IS NOT NULL),
		                 (SELECT max(completed_at) FROM withdrawals WHERE blockchain_id = network.id
		                     AND kind = 'gas_top_up' AND completed_at IS NOT NULL))`,
	},
	{
		lane: "history",
		waiting: `SELECT min(created_at) FROM history_backfill_jobs WHERE blockchain_id = network.id
		             AND status = 'pending'`,
		progressed: `SELECT max(completed_at) FROM history_backfill_jobs WHERE blockchain_id = network.id
		                AND status = 'completed'`,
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
		Kind      string  `gorm:"column:kind"`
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
	if err := c.db.WithContext(ctx).Raw(fmt.Sprintf(sweepsWaitingForNativeFundsQuery, metricsMaxSeries)).
		Scan(&unfunded).Error; err != nil {
		return nil, fmt.Errorf("collect sweeps waiting for native funds: %w", err)
	}

	samples := make([]metricsSample, 0, len(unswept)+len(unlanded)+len(stalled)+len(drifts)+len(unfunded))
	for _, row := range unfunded {
		samples = append(samples, metricsSample{
			name: "fiatless_sweeps_waiting_for_native_funds", kind: "gauge",
			help: "Queued sweeps whose fee ceiling the ledger's native balance on the network cannot hold; they " +
				"wait unclaimed, spending no attempt, until the treasury is funded and counted.",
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
			help: "Seconds since the oldest confirmed deposit of a swept asset that no sweep has confirmed since, nor " +
				"the planner found empty or below its minimum, or on Bitcoin a deposit coin no consolidation took; " +
				"only deposits from the last " + unsweptCreditWindow + " are read. auto_sweep is off while a " +
				"person has the network's Auto sweep off.",
			labels: map[string]string{"network_id": row.NetworkID, "asset_id": row.AssetID, "auto_sweep": row.AutoSweep},
			value:  row.Seconds,
		})
	}
	for _, row := range unlanded {
		samples = append(samples, metricsSample{
			name: "fiatless_withdrawal_unlanded_seconds", kind: "gauge",
			help: "Seconds since the oldest broadcast or confirming withdrawal of its kind whose transaction is not " +
				"on chain was broadcast.",
			labels: map[string]string{"network_id": row.NetworkID, "kind": row.Kind}, value: row.Seconds,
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
