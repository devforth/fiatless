package server

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-co-op/gocron/v2"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/applog"
	"github.com/devforth/fiatless/application/backend/internal/buildinfo"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/routes"
)

// Backlog series only; scrapes are cached so an aggressive interval cannot load the database.
const (
	metricsTimeout    = 3 * time.Second
	metricsCacheTTL   = 5 * time.Second
	metricsMaxSeries  = 500
	metricsLabelLimit = 64
)

// Each endpoint's head by its own index: a backlog grows with outsider dust.
const webhookDueAgeSQL = `
	SELECT coalesce(extract(epoch FROM (clock_timestamp() - min(head.next_attempt_at))), 0)
	  FROM webhook_endpoints AS endpoint
	 CROSS JOIN LATERAL (
	       SELECT delivery.next_attempt_at
	         FROM webhook_deliveries AS delivery
	        WHERE delivery.webhook_endpoint_id = endpoint.id AND delivery.status = 'pending'
	          AND delivery.attempt_count < delivery.max_attempts
	        ORDER BY delivery.next_attempt_at, delivery.created_at, delivery.id
	        LIMIT 1) AS head
	 WHERE endpoint.status = 'active' AND head.next_attempt_at <= clock_timestamp()`

// The live statuses through their partial indexes; failed and superseded are running totals, so no scrape reads them.
const webhookDeliveriesSQL = `
	SELECT 'pending', count(*) FROM webhook_deliveries WHERE status = 'pending'
	UNION ALL SELECT 'delivering', count(*) FROM webhook_deliveries WHERE status = 'delivering'
	UNION ALL SELECT status, sum(total)::bigint FROM webhook_delivery_totals GROUP BY status`

// Claimed again at every retry, so one mid-claim counts until its claim signs.
const withdrawalsOverTheFeeLimitSQL = `
	SELECT payout.blockchain_id::text, payout.kind, count(*) FROM withdrawals AS payout
	 WHERE payout.status IN ('queued', 'signing') AND payout.last_error = '` + outbound.FeeAboveLimitCode + `'
	   AND NOT EXISTS (
	       SELECT 1 FROM signed_transaction_intents AS intent
	        WHERE intent.withdrawal_id = payout.id AND intent.withdrawal_fencing_token = payout.lease_fencing_token)
	 GROUP BY payout.blockchain_id, payout.kind`

// What a reorg took: confirmed payouts nothing has paid since, and any other settled move that may still land. A failed
// EVM payout is never sent again, so every later payout waits on its empty nonce; a sweep's address waits for the
// sweep. From each network's reverted transactions and lost proofs.
var payoutsOffChainSQL = `
	SELECT moved.blockchain_id::text, count(*)
	  FROM blockchains AS network
	 CROSS JOIN LATERAL ` + outbound.TakenByReorg("blockchain_id = network.id", "moved") + `
	 WHERE (moved.kind = 'payout' OR moved.payment_hold_id IS NOT NULL) AND moved.status = 'confirmed'
	       AND ` + outbound.Unpaid("moved") + `
	    OR ` + outbound.MayLandAgain("moved") + `
	 GROUP BY moved.blockchain_id`

type metricsSample struct {
	name   string
	labels map[string]string
	value  float64
	help   string
	kind   string
}

type metricsCollector struct {
	db        *gorm.DB
	scheduler gocron.Scheduler
	ready     readinessCheck

	mu       sync.Mutex
	rendered string
	expires  time.Time
	now      func() time.Time

	unswept   unsweptReads
	oldestDue oldestDueReads
	kept      keptTotalsReads
	// The networks halted by a treasury this seed does not derive; nil composes none.
	halts func() []provisioning.TreasuryHalt
}

func newMetricsCollector(db *gorm.DB, scheduler gocron.Scheduler, ready readinessCheck) *metricsCollector {
	return &metricsCollector{db: db, scheduler: scheduler, ready: ready, now: time.Now}
}

func registerMetricsRoute(router *routes.Router, collector *metricsCollector) {
	router.HandleFunc("GET /api/v1/admin/metrics", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), metricsTimeout)
		defer cancel()

		body, err := collector.render(ctx)
		if err != nil {
			// Never look successful with missing series: an absent backlog gauge reads as "backlog is zero".
			// The body names nothing, so the log is where FiatlessTargetDown's runbook reads why.
			applog.L().Error("the metrics scrape failed", "error", err)
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("# metrics unavailable\n"))
			return
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(body))
	})
}

func (c *metricsCollector) render(ctx context.Context) (string, error) {
	if c == nil {
		return "", fmt.Errorf("metrics collector is not initialized")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if now := c.now(); now.Before(c.expires) && c.rendered != "" {
		return c.rendered, nil
	}
	if c.db == nil {
		return "", fmt.Errorf("metrics collector has no database")
	}
	samples, err := c.collect(ctx)
	if err != nil {
		return "", err
	}
	rendered := renderPrometheusText(samples)
	c.rendered = rendered
	c.expires = c.now().Add(metricsCacheTTL)
	return rendered, nil
}

type stateCountQuery struct {
	metric string
	help   string
	label  string
	// A withdrawals count: its kind label is the statement's second column.
	byKind bool
	// Must return the label value, the kind when byKind, and the count.
	sql string
}

var metricsStateQueries = []stateCountQuery{
	{
		metric: "fiatless_withdrawals",
		help:   "Withdrawals by durable status and kind (payout, sweep or gas_top_up).",
		label:  "status", byKind: true,
		sql: `SELECT status, kind, count(*) FROM withdrawals GROUP BY status, kind`,
	},
	{
		metric: "fiatless_withdrawals_over_the_fee_limit",
		help: "Withdrawals whose network fee at today's price is above what their lane may sign, by network and " +
			"kind; they wait unsigned, spending no attempt, until the price falls or the limit is raised.",
		label: "network_id", byKind: true,
		sql: withdrawalsOverTheFeeLimitSQL,
	},
	{
		metric: "fiatless_webhook_deliveries",
		help: "Webhook deliveries by status: pending and delivering as they stand; failed and superseded count every " +
			"delivery that ever ended so, and removing old deliveries never lowers them. Delivered ones are not counted.",
		label: "status",
		sql:   webhookDeliveriesSQL,
	},
	{
		metric: "fiatless_outbound_reconciliation_cases",
		help:   "Outbound reconciliation cases by status; anything not resolved is operator work.",
		label:  "status",
		sql:    `SELECT status, count(*) FROM outbound_reconciliation_cases GROUP BY status`,
	},
	{
		metric: "fiatless_payouts_off_chain",
		help: "Ended payouts, sweeps and gas top-ups that a chain reorganisation left without the transaction that ended " +
			"them, their own or another, by network: confirmed payouts, and held payments sent to an address, that have " +
			"no transaction of their own on chain, or only ones that did not pay them, and any other that may still " +
			"land. On Bitcoin only payouts are counted.",
		label: "network_id",
		sql:   payoutsOffChainSQL,
	},
	{
		metric: "fiatless_held_payment_oldest_seconds",
		help: "Seconds the held payment open longest on a network has waited: for the shop's answer, for an operator's " +
			"approval, or on its way to an address. A payment that is not confirmed any more is left out.",
		label: "network_id",
		sql: `SELECT hold.blockchain_id::text,
		             max(extract(epoch FROM clock_timestamp() - COALESCE(hold.answered_at, hold.created_at)))::bigint
		        FROM payment_holds AS hold JOIN chain_transactions AS payment ON payment.id = hold.chain_transaction_id
		       WHERE hold.status IN ('waiting', 'needs_approval', 'sending') AND payment.state = 'confirmed'
		       GROUP BY hold.blockchain_id`,
	},
	{
		metric: "fiatless_history_backfill_jobs",
		help:   "Wallet history backfill jobs by status.",
		label:  "status",
		sql:    `SELECT status, count(*) FROM history_backfill_jobs GROUP BY status`,
	},
	{
		metric: "fiatless_history_backfill_attempts_exhausted",
		help: "Customer addresses and treasuries whose history failed after its job spent every attempt, by " +
			"network; Retry in the console enrolls one again.",
		label: "network_id",
		sql: `SELECT blockchain_id::text, count(*) FROM (
		          SELECT blockchain_id, history_sync_status, history_sync_failure_code FROM deposit_wallets
		           WHERE status = 'active'
		          UNION ALL
		          SELECT blockchain_id, history_sync_status, history_sync_failure_code FROM wallet_meta) AS subject
		       WHERE history_sync_status = 'failed' AND history_sync_failure_code = 'history_backfill_attempts_exhausted'
		       GROUP BY blockchain_id`,
	},
	{
		metric: "fiatless_wallet_history_sync",
		help: "Active deposit wallets by history sync status; only 'completed' is ever consolidated, and " +
			"'used_before' never is: an operator's case, not a stall.",
		label: "status",
		// The codes ops.ResumeWalletHistory refuses: the address was never fresh.
		sql: `SELECT CASE WHEN history_sync_status = 'failed' AND history_sync_failure_code IN (
		                       'history_address_used_before', 'history_evm_node_state_nonce_nonzero',
		                       'history_evm_node_state_code_present')
		                  THEN 'used_before' ELSE history_sync_status END, count(*)
		        FROM deposit_wallets WHERE status = 'active' GROUP BY 1`,
	},
	{
		metric: "fiatless_bitcoin_sweep_runs",
		help:   "Bitcoin consolidation runs by status; withdrawals spend the treasury, so a stalled run blocks payouts.",
		label:  "status",
		sql:    `SELECT status, count(*) FROM bitcoin_sweep_runs WHERE payment_hold_id IS NULL GROUP BY status`,
	},
	{
		metric: "fiatless_deposit_gap_incidents_open",
		help: "Open deposit reconciliation incidents by kind: deposit_gap is money on chain at a customer address " +
			"no decoded deposit accounts for; ledger_above_chain is the ledger counting money the chain does not hold.",
		label: "kind",
		sql:   `SELECT kind, count(*) FROM deposit_gap_incidents WHERE status = 'open' GROUP BY kind`,
	},
	{
		metric: "fiatless_deposit_balance_read_failures",
		help:   "Active deposit wallets whose last on-chain balance read failed, by network; none of them is compared.",
		label:  "network_id",
		sql: `SELECT deposit.blockchain_id::text, count(*)
		        FROM deposit_balance_read_failures AS failure
		        JOIN deposit_wallets AS deposit ON deposit.id = failure.deposit_wallet_id
		       WHERE failure.failed_at IS NOT NULL AND deposit.status = 'active'
		       GROUP BY deposit.blockchain_id`,
	},
	{
		metric: "fiatless_treasury_incidents_unacknowledged",
		help: "Treasury incidents no operator has acknowledged, by kind; failed_payout_landed is a payout that failed, " +
			"or was confirmed on another transaction, and that the treasury paid after all.",
		label: "kind",
		sql:   `SELECT kind, count(*) FROM treasury_incidents WHERE acknowledged_at IS NULL GROUP BY kind`,
	},
	{
		metric: "fiatless_lane_items_quarantined",
		help:   "Lane items set aside for an operator after failing the same way five times in a row, by lane.",
		label:  "lane",
		sql: `SELECT lane, count(*) FROM lane_item_quarantine
		       WHERE quarantined_at IS NOT NULL AND failure_code <> '` + outbound.DepositKeyMismatchCode + `'
		       GROUP BY lane`,
	},
	{
		metric: "fiatless_deposit_keys_set_aside",
		help: "Customer addresses' assets set aside at once because the address's key derives another address, by " +
			"network: nothing signs their sweeps until the seed that issued them is back and an operator returns them.",
		label: "network_id",
		sql: `SELECT blockchain_id::text, count(*) FROM lane_item_quarantine
		       WHERE quarantined_at IS NOT NULL AND failure_code = '` + outbound.DepositKeyMismatchCode + `'
		       GROUP BY blockchain_id`,
	},
}

func (c *metricsCollector) collect(ctx context.Context) ([]metricsSample, error) {
	release, revision := buildinfo.Get()
	samples := []metricsSample{{
		name: "fiatless_up", kind: "gauge", value: 1,
		help: "Always 1 when the API can read its own operational state.",
	}, {
		name: "fiatless_build_info", kind: "gauge", value: 1,
		labels: map[string]string{"version": release, "commit": revision},
		help:   "Always 1; its labels name the release and the commit this replica runs.",
	}}

	for _, query := range metricsStateQueries {
		collected, err := c.collectStateCounts(ctx, query)
		if err != nil {
			return nil, err
		}
		samples = append(samples, collected...)
	}

	var unpublished float64
	if err := c.db.WithContext(ctx).Raw(
		`SELECT count(*) FROM outbox_events WHERE published_at IS NULL`,
	).Scan(&unpublished).Error; err != nil {
		return nil, fmt.Errorf("count unpublished outbox events: %w", err)
	}
	samples = append(samples, metricsSample{
		name: "fiatless_outbox_events_unpublished", kind: "gauge", value: unpublished,
		help: "Durable events not yet fanned out to webhook deliveries.",
	})

	var oldest float64
	if err := c.db.WithContext(ctx).Raw(`
		SELECT coalesce(
		    extract(epoch FROM (clock_timestamp() - min(occurred_at))), 0)
		  FROM outbox_events WHERE published_at IS NULL
	`).Scan(&oldest).Error; err != nil {
		return nil, fmt.Errorf("age unpublished outbox events: %w", err)
	}
	samples = append(samples, metricsSample{
		name: "fiatless_outbox_oldest_unpublished_seconds", kind: "gauge", value: oldest,
		help: "Age of the oldest unpublished event; 0 when the outbox is drained.",
	})

	var due float64
	if err := c.db.WithContext(ctx).Raw(webhookDueAgeSQL).Scan(&due).Error; err != nil {
		return nil, fmt.Errorf("age due webhook deliveries: %w", err)
	}
	samples = append(samples, metricsSample{
		name: "fiatless_webhook_oldest_due_delivery_seconds", kind: "gauge", value: due,
		help: "How long the oldest delivery due to an active endpoint has waited past its attempt time; 0 when " +
			"none is due.",
	})

	var halted float64
	if err := c.db.WithContext(ctx).Raw(
		`SELECT count(*) FROM chain_sync_checkpoints WHERE halted_at IS NOT NULL`,
	).Scan(&halted).Error; err != nil {
		return nil, fmt.Errorf("count halted chain sync checkpoints: %w", err)
	}
	samples = append(samples, metricsSample{
		name: "fiatless_chain_sync_checkpoints_halted", kind: "gauge", value: halted,
		help: "Scanner streams frozen by a halt; each one needs https://fiatless.devforth.io/operate/incidents/halted-scanner.",
	})

	var recovery float64
	if err := c.db.WithContext(ctx).Raw(`SELECT public.recovery_hold_open()::int`).Scan(&recovery).Error; err != nil {
		return nil, fmt.Errorf("read the recovery hold: %w", err)
	}
	samples = append(samples, metricsSample{
		name: "fiatless_recovery_hold_open", kind: "gauge", value: recovery,
		help: "1 while a point-in-time recovery holds every payout, sweep and new deposit address until an " +
			"operator accepts it (fiatless recovery-status); nothing clears it by itself.",
	})

	checkpoints, err := c.collectCheckpointAges(ctx)
	if err != nil {
		return nil, err
	}
	samples = append(samples, checkpoints...)

	money, err := c.collectMoneyNotMoving(ctx)
	if err != nil {
		return nil, err
	}
	samples = append(samples, money...)
	checks, err := c.oldestDueChecks(ctx)
	if err != nil {
		return nil, err
	}
	samples = append(samples, checks...)
	samples = append(samples, c.keptTotalsDrift()...)

	approval, err := c.collectPayoutApproval(ctx)
	if err != nil {
		return nil, err
	}
	samples = append(samples, approval...)
	security, err := c.collectSecurityChanges(ctx)
	if err != nil {
		return nil, err
	}
	samples = append(samples, security...)
	samples = append(samples, collectRetainedBlocks()...)

	if c.ready != nil {
		ready := 0.0
		if c.ready(ctx).Status == readinessReady {
			ready = 1
		}
		samples = append(samples, metricsSample{
			name: "fiatless_ready", kind: "gauge", value: ready,
			help: "1 while GET /readyz answers ready; 0 while it answers starting or degraded.",
		})
	}

	if c.halts != nil {
		for _, halt := range c.halts() {
			samples = append(samples, metricsSample{
				name: "fiatless_treasury_binding_halted", kind: "gauge", value: 1,
				labels: map[string]string{"network_id": halt.BlockchainID.String()},
				help: "1 for each network whose seed derives another treasury than the bound one: it issues no " +
					"address and pays and sweeps nothing until the seed returns or a re-bind and a restart.",
			})
		}
	}

	taskHealth, err := c.collectTaskHealth(ctx)
	if err != nil {
		return nil, err
	}
	samples = append(samples, taskHealth...)
	if err := c.nameNetworks(ctx, samples); err != nil {
		return nil, err
	}
	return samples, nil
}

// Every per-network series also names its network by code, for an alert to print; network_id stays its key.
func (c *metricsCollector) nameNetworks(ctx context.Context, samples []metricsSample) error {
	var rows []struct {
		ID   string `gorm:"column:id"`
		Code string `gorm:"column:code"`
	}
	if err := c.db.WithContext(ctx).Raw(`
		SELECT blockchain.id::text AS id, chain.code
		  FROM blockchains AS blockchain
		  JOIN chains AS chain ON chain.id = blockchain.chain_id
	`).Scan(&rows).Error; err != nil {
		return fmt.Errorf("name the networks: %w", err)
	}
	codes := make(map[string]string, len(rows))
	for _, row := range rows {
		codes[row.ID] = row.Code
	}
	for _, sample := range samples {
		if code := codes[sample.labels["network_id"]]; code != "" {
			sample.labels["network"] = code
		}
	}
	return nil
}

// Only the tasks this process schedules: a row a release stopped writing must not page forever.
func (c *metricsCollector) collectTaskHealth(ctx context.Context) ([]metricsSample, error) {
	type taskRow struct {
		Task                string  `gorm:"column:task_name"`
		HeartbeatAge        float64 `gorm:"column:heartbeat_age"`
		SuccessAge          float64 `gorm:"column:success_age"`
		RunningSeconds      float64 `gorm:"column:running_seconds"`
		ConsecutiveFailures float64 `gorm:"column:consecutive_failures"`
	}
	var scheduled []string
	if c.scheduler != nil {
		for _, job := range c.scheduler.Jobs() {
			scheduled = append(scheduled, job.Name())
		}
	}
	if len(scheduled) == 0 {
		return nil, nil
	}
	var rows []taskRow
	if err := c.db.WithContext(ctx).Raw(fmt.Sprintf(`
		SELECT task_name,
		       extract(epoch FROM (clock_timestamp() - updated_at)) AS heartbeat_age,
		       -- A lane that has never succeeded reports -1 rather than 0:
		       -- "just succeeded" and "never succeeded" must not share a value.
		       coalesce(extract(epoch FROM (clock_timestamp() - last_success_at)), -1)
		           AS success_age,
		       CASE WHEN state = 'running'
		            THEN extract(epoch FROM (clock_timestamp() - last_started_at))
		            ELSE 0 END AS running_seconds,
		       consecutive_failures
		  FROM task_health
		 WHERE task_name IN (?)
		 ORDER BY task_name
		 LIMIT %d
	`, metricsMaxSeries), scheduled).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("collect task health: %w", err)
	}
	samples := make([]metricsSample, 0, 4*len(rows))
	for _, row := range rows {
		labels := map[string]string{"task": row.Task}
		samples = append(samples,
			metricsSample{
				name: "fiatless_task_heartbeat_age_seconds", kind: "gauge",
				help:   "Seconds since a scheduled task last recorded any outcome.",
				labels: labels, value: row.HeartbeatAge,
			},
			metricsSample{
				name: "fiatless_task_last_success_age_seconds", kind: "gauge",
				help:   "Seconds since a scheduled task last completed successfully; -1 when it never has.",
				labels: labels, value: row.SuccessAge,
			},
			metricsSample{
				name: "fiatless_task_running_seconds", kind: "gauge",
				help:   "Seconds the current run has been in flight; 0 when the task is idle.",
				labels: labels, value: row.RunningSeconds,
			},
			metricsSample{
				name: "fiatless_task_consecutive_failures", kind: "gauge",
				help:   "Failed cycles since the lane last completed two clean cycles in a row; a lane failing every cycle still heart-beats.",
				labels: labels, value: row.ConsecutiveFailures,
			},
		)
	}
	return samples, nil
}

func (c *metricsCollector) collectStateCounts(
	ctx context.Context,
	query stateCountQuery,
) ([]metricsSample, error) {
	type stateCountRow struct {
		Label string `gorm:"column:label"`
		Kind  string `gorm:"column:kind"`
		Count int64  `gorm:"column:count"`
	}
	var rows []stateCountRow
	columns := "label, count"
	if query.byKind {
		columns = "label, kind, count"
	}
	statement := fmt.Sprintf(
		"SELECT %[1]s FROM (%[2]s) AS grouped(%[1]s) LIMIT %[3]d",
		columns, query.sql, metricsMaxSeries)
	if err := c.db.WithContext(ctx).Raw(statement).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("collect %s: %w", query.metric, err)
	}
	samples := make([]metricsSample, 0, len(rows))
	for _, row := range rows {
		labels := map[string]string{query.label: row.Label}
		if query.byKind {
			labels["kind"] = row.Kind
		}
		samples = append(samples, metricsSample{
			name: query.metric, kind: "gauge", help: query.help, labels: labels, value: float64(row.Count),
		})
	}
	return samples, nil
}

func (c *metricsCollector) collectCheckpointAges(ctx context.Context) ([]metricsSample, error) {
	type checkpointRow struct {
		Network    string   `gorm:"column:network"`
		Stream     string   `gorm:"column:stream"`
		Age        float64  `gorm:"column:age"`
		Next       float64  `gorm:"column:next_position"`
		LagBlocks  *float64 `gorm:"column:lag_blocks"`
		LagSeconds *float64 `gorm:"column:lag_seconds"`
		BlockAge   *float64 `gorm:"column:block_age"`
	}
	var rows []checkpointRow
	// Lag is read against the head the scanner last observed; a halted stream reports none, ScannerHalted owns it.
	// Age is from the last successful step: every claim and failure also moves updated_at.
	if err := c.db.WithContext(ctx).Raw(fmt.Sprintf(`
		SELECT checkpoint.blockchain_id::text AS network, checkpoint.stream,
		       extract(epoch FROM (clock_timestamp() -
		           coalesce(checkpoint.last_successful_scan_at, checkpoint.created_at))) AS age,
		       checkpoint.next_position,
		       CASE WHEN checkpoint.halted_at IS NULL AND checkpoint.observed_position IS NOT NULL
		            THEN greatest(checkpoint.observed_position - (checkpoint.next_position - 1), 0)
		       END AS lag_blocks,
		       -- An unknown head or block time stays NULL: greatest() would turn it into 0.
		       CASE WHEN checkpoint.halted_at IS NOT NULL OR checkpoint.observed_position IS NULL THEN NULL
		            WHEN checkpoint.observed_position < checkpoint.next_position THEN 0
		            WHEN block.block_time IS NULL THEN NULL
		            ELSE greatest(extract(epoch FROM (clock_timestamp() - block.block_time)), 0)
		       END AS lag_seconds,
		       extract(epoch FROM (clock_timestamp() - block.block_time)) AS block_age
		  FROM chain_sync_checkpoints AS checkpoint
		  LEFT JOIN chain_blocks AS block
		    ON block.id = checkpoint.last_block_id AND block.blockchain_id = checkpoint.blockchain_id
		 ORDER BY checkpoint.blockchain_id, checkpoint.stream
		 LIMIT %d
	`, metricsMaxSeries)).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("collect chain sync checkpoints: %w", err)
	}
	samples := make([]metricsSample, 0, 5*len(rows))
	for _, row := range rows {
		labels := map[string]string{"network_id": row.Network, "stream": row.Stream}
		samples = append(samples,
			metricsSample{
				name: "fiatless_chain_sync_checkpoint_age_seconds", kind: "gauge",
				help: "Seconds since a scanner stream last completed a step against its node; " +
					"a step at the head with no new block counts.",
				labels: labels, value: row.Age,
			},
			metricsSample{
				name: "fiatless_chain_sync_checkpoint_position", kind: "gauge",
				help:   "Next block position each scanner stream will read.",
				labels: labels, value: row.Next,
			},
		)
		if row.LagBlocks != nil {
			samples = append(samples, metricsSample{
				name: "fiatless_chain_sync_lag_blocks", kind: "gauge",
				help:   "Blocks between the node's head, as the scanner last observed it, and the last block it scanned.",
				labels: labels, value: *row.LagBlocks,
			})
		}
		if row.LagSeconds != nil {
			samples = append(samples, metricsSample{
				name: "fiatless_chain_sync_lag_seconds", kind: "gauge",
				help: "While a stream is behind the node's head, the age of the newest block it has scanned; " +
					"0 at the head.",
				labels: labels, value: *row.LagSeconds,
			})
		}
		if row.BlockAge != nil {
			samples = append(samples, metricsSample{
				name: "fiatless_chain_sync_block_age_seconds", kind: "gauge",
				help:   "Age of the newest block a scanner stream has scanned, by the block's own time, at the head too.",
				labels: labels, value: *row.BlockAge,
			})
		}
	}
	return samples, nil
}

func renderPrometheusText(samples []metricsSample) string {
	// Prometheus wants each metric's series contiguous under one HELP/TYPE header, so group first.
	order := make([]string, 0, len(samples))
	grouped := make(map[string][]metricsSample, len(samples))
	for _, sample := range samples {
		if _, seen := grouped[sample.name]; !seen {
			order = append(order, sample.name)
		}
		grouped[sample.name] = append(grouped[sample.name], sample)
	}

	var builder strings.Builder
	for _, name := range order {
		group := grouped[name]
		if group[0].help != "" {
			fmt.Fprintf(&builder, "# HELP %s %s\n", name, escapeMetricHelp(group[0].help))
		}
		kind := group[0].kind
		if kind == "" {
			kind = "gauge"
		}
		fmt.Fprintf(&builder, "# TYPE %s %s\n", name, kind)
		for _, sample := range group {
			builder.WriteString(name)
			builder.WriteString(renderMetricLabels(sample.labels))
			builder.WriteString(" ")
			builder.WriteString(strconv.FormatFloat(sample.value, 'g', -1, 64))
			builder.WriteString("\n")
		}
	}
	return builder.String()
}

func renderMetricLabels(labels map[string]string) string {
	if len(labels) == 0 {
		return ""
	}
	names := make([]string, 0, len(labels))
	for name := range labels {
		names = append(names, name)
	}
	sort.Strings(names)

	pairs := make([]string, 0, len(names))
	for _, name := range names {
		pairs = append(pairs, fmt.Sprintf(
			`%s="%s"`, name, escapeMetricLabelValue(labels[name])))
	}
	return "{" + strings.Join(pairs, ",") + "}"
}

func escapeMetricLabelValue(value string) string {
	if len(value) > metricsLabelLimit {
		value = value[:metricsLabelLimit]
	}
	replacer := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)
	return replacer.Replace(value)
}

func escapeMetricHelp(help string) string {
	replacer := strings.NewReplacer(`\`, `\\`, "\n", `\n`)
	return replacer.Replace(help)
}
