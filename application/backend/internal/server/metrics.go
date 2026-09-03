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

	"github.com/gorilla/mux"
	"gorm.io/gorm"
)

// The metrics endpoint answers one question: is money stuck? Every series below
// is a backlog or a parked state machine — the things an operator must page on.
// Deliberately no request histograms or runtime gauges: those belong to the
// proxy and the Go runtime exporter, and adding them here would mean a
// dependency and a second source of truth.
//
// Scrapes are served from a short cache so an aggressive Prometheus interval,
// or several replicas behind one address, cannot turn observability into
// database load.
const (
	metricsTimeout    = 3 * time.Second
	metricsCacheTTL   = 5 * time.Second
	metricsMaxSeries  = 500
	metricsLabelLimit = 64
)

type metricsSample struct {
	name   string
	labels map[string]string
	value  float64
	help   string
	kind   string
}

type metricsCollector struct {
	db *gorm.DB

	mu       sync.Mutex
	rendered string
	expires  time.Time
	now      func() time.Time
}

func newMetricsCollector(db *gorm.DB) *metricsCollector {
	return &metricsCollector{db: db, now: time.Now}
}

func registerMetricsRoute(router *mux.Router, collector *metricsCollector) {
	router.HandleFunc("/api/v1/metrics", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), metricsTimeout)
		defer cancel()

		body, err := collector.render(ctx)
		if err != nil {
			// A scrape must never look successful with missing series: an absent
			// backlog gauge would read as "backlog is zero".
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("# metrics unavailable\n"))
			return
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(body))
	}).Methods(http.MethodGet)
}

func (c *metricsCollector) render(ctx context.Context) (string, error) {
	if c == nil {
		return "", fmt.Errorf("metrics collector is not initialized")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	// A cached scrape is served without touching the database at all, so a
	// database that has just become unreachable still yields the last known
	// state instead of an immediate hole in the series.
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

// stateCountQuery is one grouped count. Keeping the shape uniform means a new
// state machine becomes one row here rather than new rendering code.
type stateCountQuery struct {
	metric string
	help   string
	label  string
	// sql must return exactly two columns: the label value and the count.
	sql string
}

var metricsStateQueries = []stateCountQuery{
	{
		metric: "fiatless_deposit_wallets",
		help:   "Deposit wallets by allocation status.",
		label:  "status",
		sql:    `SELECT status, count(*) FROM deposit_wallets GROUP BY status`,
	},
	{
		metric: "fiatless_withdrawals",
		help:   "Withdrawals by durable status.",
		label:  "status",
		sql:    `SELECT status, count(*) FROM withdrawals GROUP BY status`,
	},
	{
		metric: "fiatless_webhook_deliveries",
		help:   "Webhook deliveries by status.",
		label:  "status",
		sql:    `SELECT status, count(*) FROM webhook_deliveries GROUP BY status`,
	},
	{
		metric: "fiatless_outbound_reconciliation_cases",
		help:   "Outbound reconciliation cases by status; anything not resolved is operator work.",
		label:  "status",
		sql:    `SELECT status, count(*) FROM outbound_reconciliation_cases GROUP BY status`,
	},
	{
		metric: "fiatless_outbound_reorg_cases",
		help:   "Outbound canonical reorg cases by status.",
		label:  "status",
		sql:    `SELECT status, count(*) FROM outbound_canonical_reorg_cases GROUP BY status`,
	},
	{
		metric: "fiatless_evm_sweep_reconciliation_cases",
		help:   "EVM sweep reconciliation cases by status.",
		label:  "status",
		sql:    `SELECT status, count(*) FROM evm_sweep_reconciliation_cases GROUP BY status`,
	},
	{
		// The outbound lane has had this since migration 30's sibling; the sweep
		// lane did not, so a sweep whose settled transaction was orphaned and
		// parked for operator attention was invisible to monitoring.
		metric: "fiatless_evm_sweep_reorg_cases",
		help:   "EVM sweep canonical reorg cases by status; operator_attention is human work.",
		label:  "status",
		sql:    `SELECT status, count(*) FROM evm_sweep_canonical_reorg_cases GROUP BY status`,
	},
	{
		metric: "fiatless_history_backfill_jobs",
		help:   "Wallet history backfill jobs by status.",
		label:  "status",
		sql:    `SELECT status, count(*) FROM history_backfill_jobs GROUP BY status`,
	},
	{
		// The silent one. A wallet whose history never reaches 'completed' is
		// skipped by every consolidation query without producing an error
		// anywhere, so a deployment can run a full sweep schedule, consolidate
		// nothing, and look entirely healthy.
		metric: "fiatless_wallet_history_sync",
		help:   "Active deposit wallets by history sync status; only 'completed' is ever consolidated.",
		label:  "status",
		sql: `SELECT history_sync_status, count(*) FROM deposit_wallets
		       WHERE status = 'active' GROUP BY history_sync_status`,
	},
	{
		// Consolidation, planning half. A session parked in 'queued' or
		// 'planning' is a treasury that is not being funded, and until this
		// series existed the only consolidation gauges were the exception
		// tables — which stay at zero while nothing happens at all.
		metric: "fiatless_evm_sweep_sessions",
		help:   "EVM consolidation sessions by status; queued/planning that never drains is a stalled lane.",
		label:  "status",
		sql:    `SELECT status, count(*) FROM evm_sweep_sessions GROUP BY status`,
	},
	{
		metric: "fiatless_evm_sweep_items",
		help:   "EVM consolidation items by status; queued is per-wallet work still owed to the treasury.",
		label:  "status",
		sql:    `SELECT status, count(*) FROM evm_sweep_items GROUP BY status`,
	},
	{
		metric: "fiatless_bitcoin_sweep_runs",
		help:   "Bitcoin consolidation runs by status; withdrawals spend the treasury, so a stalled run blocks payouts.",
		label:  "status",
		sql:    `SELECT status, count(*) FROM bitcoin_sweep_runs GROUP BY status`,
	},
	{
		metric: "fiatless_chain_ingest_conflicts",
		help: "Open canonical ingestion conflicts by source pair; " +
			"a node and an indexer disagreeing about the same event.",
		label: "sources",
		sql: `SELECT incumbent_source || '->' || observed_source, count(*)
		        FROM chain_ingest_conflicts WHERE status = 'open'
		       GROUP BY incumbent_source, observed_source`,
	},
}

func (c *metricsCollector) collect(ctx context.Context) ([]metricsSample, error) {
	samples := []metricsSample{{
		name: "fiatless_up", kind: "gauge", value: 1,
		help: "Always 1 when the API can read its own operational state.",
	}}

	for _, query := range metricsStateQueries {
		collected, err := c.collectStateCounts(ctx, query)
		if err != nil {
			return nil, err
		}
		samples = append(samples, collected...)
	}

	// The outbox is the single most important backlog: an event that never
	// publishes is a callback the integrator never receives.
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

	// Age, not count, is what distinguishes a healthy queue from a stalled one.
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

	// A halted scanner stops advancing, so its checkpoint age climbs forever
	// and looks identical to a scanner that is merely behind. This series says
	// which it is, and it is the one an operator has a runbook for.
	var halted float64
	if err := c.db.WithContext(ctx).Raw(
		`SELECT count(*) FROM chain_sync_checkpoints WHERE halted_at IS NOT NULL`,
	).Scan(&halted).Error; err != nil {
		return nil, fmt.Errorf("count halted chain sync checkpoints: %w", err)
	}
	samples = append(samples, metricsSample{
		name: "fiatless_chain_sync_checkpoints_halted", kind: "gauge", value: halted,
		help: "Scanner streams frozen by a halt; each one needs docs/runbooks/halted-chain-recovery.md.",
	})

	checkpoints, err := c.collectCheckpointAges(ctx)
	if err != nil {
		return nil, err
	}
	samples = append(samples, checkpoints...)

	taskHealth, err := c.collectTaskHealth(ctx)
	if err != nil {
		return nil, err
	}
	return append(samples, taskHealth...), nil
}

// collectTaskHealth exports the persisted per-task heartbeat. Counts alone
// cannot see a dead lane: every backlog gauge simply stops moving, which is
// indistinguishable from a lane with no work. These are the series that tell
// the difference, and they are the same rows /readyz reads.
func (c *metricsCollector) collectTaskHealth(ctx context.Context) ([]metricsSample, error) {
	type taskRow struct {
		Task                string  `gorm:"column:task_name"`
		HeartbeatAge        float64 `gorm:"column:heartbeat_age"`
		SuccessAge          float64 `gorm:"column:success_age"`
		RunningSeconds      float64 `gorm:"column:running_seconds"`
		ConsecutiveFailures float64 `gorm:"column:consecutive_failures"`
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
		 ORDER BY task_name
		 LIMIT %d
	`, metricsMaxSeries)).Scan(&rows).Error; err != nil {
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
		Count int64  `gorm:"column:count"`
	}
	var rows []stateCountRow
	statement := fmt.Sprintf(
		"SELECT label, count FROM (%s) AS grouped(label, count) LIMIT %d",
		query.sql, metricsMaxSeries)
	if err := c.db.WithContext(ctx).Raw(statement).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("collect %s: %w", query.metric, err)
	}
	samples := make([]metricsSample, 0, len(rows))
	for _, row := range rows {
		samples = append(samples, metricsSample{
			name: query.metric, kind: "gauge", help: query.help,
			labels: map[string]string{query.label: row.Label},
			value:  float64(row.Count),
		})
	}
	return samples, nil
}

// collectCheckpointAges reports scanner staleness per network stream. A scanner
// that stops advancing is invisible in every count-based metric — the counts
// simply stop changing — so freshness needs its own series.
func (c *metricsCollector) collectCheckpointAges(ctx context.Context) ([]metricsSample, error) {
	type checkpointRow struct {
		Network string  `gorm:"column:network"`
		Stream  string  `gorm:"column:stream"`
		Age     float64 `gorm:"column:age"`
		Next    float64 `gorm:"column:next_position"`
	}
	var rows []checkpointRow
	if err := c.db.WithContext(ctx).Raw(fmt.Sprintf(`
		SELECT blockchain_id::text AS network, stream,
		       extract(epoch FROM (clock_timestamp() - updated_at)) AS age,
		       next_position
		  FROM chain_sync_checkpoints
		 ORDER BY blockchain_id, stream
		 LIMIT %d
	`, metricsMaxSeries)).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("collect chain sync checkpoints: %w", err)
	}
	samples := make([]metricsSample, 0, 2*len(rows))
	for _, row := range rows {
		labels := map[string]string{"network_id": row.Network, "stream": row.Stream}
		samples = append(samples,
			metricsSample{
				name: "fiatless_chain_sync_checkpoint_age_seconds", kind: "gauge",
				help:   "Seconds since a scanner stream last advanced its checkpoint.",
				labels: labels, value: row.Age,
			},
			metricsSample{
				name: "fiatless_chain_sync_checkpoint_position", kind: "gauge",
				help:   "Next block position each scanner stream will read.",
				labels: labels, value: row.Next,
			},
		)
	}
	return samples, nil
}

func renderPrometheusText(samples []metricsSample) string {
	// Prometheus requires every series of a metric to be contiguous and the
	// HELP/TYPE header to appear once, so group before writing.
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

// escapeMetricLabelValue keeps a database-sourced value from breaking the
// exposition format. Values are also truncated: a label is an identifier here,
// never a message.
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
