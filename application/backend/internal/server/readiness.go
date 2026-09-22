package server

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/go-co-op/gocron/v2"
	"gorm.io/gorm"

	schemahead "fiatless"
	"fiatless/internal/app"
	"fiatless/internal/applog"
	"fiatless/internal/tasks"
)

// Readiness answers whether an orchestrator may send this process traffic:
// database (the pool answers), schema (this binary's contracts exist and the
// migration stream is at its version, not dirty), tasks (every recurring lane
// is heart-beating, not failing every cycle, not wedged past its timeout) and
// money_lanes (enabled networks, halted scanners). The body is
// unauthenticated, so it never echoes a database or provider error, which can
// carry an API key in a node URL; the cause is logged. `starting` is un-ready
// with nothing wrong; `degraded` is un-ready and paged; both are 503.
const (
	readinessReady    = "ready"
	readinessStarting = "starting"
	readinessDegraded = "degraded"

	checkOK       = "ok"
	checkStarting = "starting"
	checkFailed   = "failed"
)

// minimumHeartbeatBudget floors the staleness allowance so a probe that raced
// one slow query does not flap a short-cycle task.
const minimumHeartbeatBudget = 60 * time.Second

// consecutiveFailureBudget is how many failed cycles without two clean cycles
// in a row make a lane un-ready. A task that fails every cycle heart-beats
// perfectly and does no work.
const consecutiveFailureBudget = 3

type readinessCheckResult struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
}

type readinessReport struct {
	Status string                 `json:"status"`
	Checks []readinessCheckResult `json:"checks"`
}

// aggregate collapses the checks; any failure wins over any starting, because
// the degraded answer is the one an operator must see.
func (r readinessReport) aggregate() string {
	status := readinessReady
	for _, check := range r.Checks {
		switch check.Status {
		case checkFailed:
			return readinessDegraded
		case checkStarting:
			status = readinessStarting
		}
	}
	return status
}

// requiredSchemaCapabilities names the contracts this binary depends on. Each
// probe reads structure only; the point is the newest entry.
var requiredSchemaCapabilities = []struct {
	name  string
	query string
}{
	{"evm nonce lanes", `
		SELECT nonce_state_id, blockchain_id, address, owner_kind, owner_id
		  FROM public.active_evm_nonce_lanes LIMIT 0`},
	{"repeatable sweep sessions", `
		SELECT id, completed_at FROM public.evm_sweep_sessions LIMIT 0`},
	{"replayable webhook deliveries", `
		SELECT id, replay_generation, replayed_from_delivery_id
		  FROM public.webhook_deliveries LIMIT 0`},
	{"persistent task health", `
		SELECT task_name, state, last_success_at, consecutive_failures
		  FROM public.task_health LIMIT 0`},
}

// readinessProbe answers from real state; the scheduler is consulted per
// request so a lane added or removed after startup is reflected.
type readinessProbe struct {
	db        *gorm.DB
	scheduler gocron.Scheduler
	lanes     []string
	// failures are the chains that were configured and did not compose. They
	// are absent from a.Chains by then, and absent looks exactly like never
	// configured -- so this is carried separately or the degradation is silent.
	failures []app.ChainFailure
}

func newReadinessProbe(a *app.App) readinessCheck {
	probe := &readinessProbe{}
	if a != nil {
		probe.db = appDatabase(a)
		probe.scheduler = a.Scheduler
		for _, chain := range a.Chains {
			probe.lanes = append(probe.lanes, chain.Name())
		}
		sort.Strings(probe.lanes)
		probe.failures = a.ChainFailures
	}
	return probe.report
}

func (p *readinessProbe) report(ctx context.Context) readinessReport {
	report := readinessReport{}
	if p == nil || p.db == nil {
		report.Checks = append(report.Checks, readinessCheckResult{
			Name: "database", Status: checkFailed, Detail: "no database is wired",
		})
		report.Status = report.aggregate()
		return report
	}

	report.Checks = append(report.Checks, p.checkDatabase(ctx))
	if report.Checks[0].Status == checkFailed {
		// Every remaining check reads the same connection; running them would
		// repeat one message four times.
		report.Status = report.aggregate()
		return report
	}
	report.Checks = append(report.Checks,
		p.checkSchema(ctx),
		p.checkChains(),
		p.checkTasks(ctx),
		p.checkMoneyLanes(ctx),
	)
	report.Status = report.aggregate()
	return report
}

func (p *readinessProbe) checkDatabase(ctx context.Context) readinessCheckResult {
	var one int
	if err := p.db.WithContext(ctx).Raw("SELECT 1").Scan(&one).Error; err != nil {
		// A pgx connection error carries the DSN — host, user, database.
		return logAndFail("database", "the database pool did not answer", err)
	}
	return readinessCheckResult{Name: "database", Status: checkOK}
}

// schemaMigrationsRow is golang-migrate's own bookkeeping row; scanned as a
// slice because this code must not assume a row exists.
type schemaMigrationsRow struct {
	Version uint64 `gorm:"column:version"`
	Dirty   bool   `gorm:"column:dirty"`
}

func (p *readinessProbe) checkSchema(ctx context.Context) readinessCheckResult {
	for _, capability := range requiredSchemaCapabilities {
		var rows int
		statement := fmt.Sprintf("SELECT count(*) FROM (%s) AS required_schema", capability.query)
		if err := p.db.WithContext(ctx).Raw(statement).Scan(&rows).Error; err != nil {
			return logAndFail("schema", capability.name+" is missing", err)
		}
	}
	// golang-migrate marks the stream dirty when a migration failed part-way and
	// records the last completed version. schemahead.Version is embedded from
	// the migration source that shipped in this image, not read from a path.
	// The catalog is asked first because the table is absent when the schema
	// was applied by something other than `migrate` (tests do), and naming an
	// absent relation is a parse error, not a NULL.
	var trackedMigrations int64
	if err := p.db.WithContext(ctx).Raw(`
		SELECT count(*)
		  FROM pg_catalog.pg_class relation
		  JOIN pg_catalog.pg_namespace space ON space.oid = relation.relnamespace
		 WHERE space.nspname = 'public' AND relation.relname = 'schema_migrations'
	`).Scan(&trackedMigrations).Error; err != nil {
		return logAndFail("schema", "the migration stream state is unreadable", err)
	}
	if trackedMigrations > 0 {
		var applied []schemaMigrationsRow
		if err := p.db.WithContext(ctx).Raw(
			`SELECT version, dirty FROM public.schema_migrations`,
		).Scan(&applied).Error; err != nil {
			return logAndFail("schema", "the migration stream state is unreadable", err)
		}
		for _, row := range applied {
			if row.Dirty {
				return readinessCheckResult{
					Name: "schema", Status: checkFailed,
					Detail: "migration stream is dirty; an upgrade stopped part-way",
				}
			}
			if row.Version != schemahead.Version {
				relation := "behind"
				if row.Version > schemahead.Version {
					relation = "ahead of"
				}
				return readinessCheckResult{
					Name: "schema", Status: checkFailed,
					Detail: fmt.Sprintf(
						"database schema is at version %d, %s the version %d this binary expects",
						row.Version, relation, schemahead.Version,
					),
				}
			}
		}
	}
	return readinessCheckResult{
		Name: "schema", Status: checkOK,
		Detail: fmt.Sprintf("%d required capabilities present", len(requiredSchemaCapabilities)),
	}
}

// taskHealthRow is one lane's persisted health, with every elapsed time
// measured by the database; a drifting container clock would report a live
// lane as stale.
type taskHealthRow struct {
	TaskName            string  `gorm:"column:task_name"`
	State               string  `gorm:"column:state"`
	CycleDelaySeconds   float64 `gorm:"column:cycle_delay_seconds"`
	TimeoutSeconds      float64 `gorm:"column:timeout_seconds"`
	IdleSeconds         float64 `gorm:"column:idle_seconds"`
	RunningSeconds      float64 `gorm:"column:running_seconds"`
	ConsecutiveFailures int     `gorm:"column:consecutive_failures"`
	// FailureAgeSeconds is NULL for a lane that has never failed, which is why
	// it is a pointer: 0 would read as "failed just now".
	FailureAgeSeconds *float64 `gorm:"column:failure_age_seconds"`
	FailureCount      int64    `gorm:"column:failure_count"`
	SuccessCount      int64    `gorm:"column:success_count"`
}

func (p *readinessProbe) checkTasks(ctx context.Context) readinessCheckResult {
	if p.scheduler == nil {
		// Fail closed: a composition with no scheduler has no lane running at all.
		return readinessCheckResult{
			Name: "tasks", Status: checkFailed, Detail: "no task scheduler is wired",
		}
	}
	// Lanes only: a one-shot per-wallet backfill is also a scheduled job, has
	// no heartbeat row, and counting it would take the replica out of rotation
	// on every wallet creation.
	scheduled := make([]string, 0, 8)
	for _, job := range p.scheduler.Jobs() {
		name := strings.TrimSpace(job.Name())
		if name == "" || !slices.Contains(job.Tags(), tasks.RecurringLaneTag) {
			continue
		}
		scheduled = append(scheduled, name)
	}
	sort.Strings(scheduled)
	if len(scheduled) == 0 {
		return readinessCheckResult{
			Name: "tasks", Status: checkOK, Detail: "no recurring lane is scheduled",
		}
	}

	var rows []taskHealthRow
	if err := p.db.WithContext(ctx).Raw(`
		SELECT task_name, state, cycle_delay_seconds, timeout_seconds,
		       extract(epoch FROM (clock_timestamp() - updated_at))        AS idle_seconds,
		       extract(epoch FROM (clock_timestamp() - last_started_at))   AS running_seconds,
		       extract(epoch FROM (clock_timestamp() - last_failure_at))   AS failure_age_seconds,
		       failure_count, success_count,
		       consecutive_failures
		  FROM public.task_health
		 WHERE task_name IN (?)
	`, scheduled).Scan(&rows).Error; err != nil {
		return logAndFail("tasks", "lane health is unreadable", err)
	}
	health := make(map[string]taskHealthRow, len(rows))
	for _, row := range rows {
		health[row.TaskName] = row
	}

	var failures, waiting, flapping []string
	for _, name := range scheduled {
		row, recorded := health[name]
		if !recorded {
			waiting = append(waiting, name)
			continue
		}
		if detail := unhealthyTask(row); detail != "" {
			failures = append(failures, name+" "+detail)
			continue
		}
		if mostlyFailing(row) {
			flapping = append(flapping, name)
		}
	}
	switch {
	case len(failures) > 0:
		return readinessCheckResult{
			Name: "tasks", Status: checkFailed,
			Detail: fmt.Sprintf("%d of %d scheduled tasks unhealthy: %s",
				len(failures), len(scheduled), strings.Join(failures, "; ")),
		}
	case len(waiting) > 0:
		return readinessCheckResult{
			Name: "tasks", Status: checkStarting,
			Detail: fmt.Sprintf("%d of %d scheduled tasks have not completed a first cycle: %s",
				len(waiting), len(scheduled), strings.Join(waiting, ", ")),
		}
	}
	detail := fmt.Sprintf("%d scheduled tasks heart-beating", len(scheduled))
	if len(flapping) > 0 {
		detail += fmt.Sprintf("; %d failing more often than succeeding (see task_health.last_error): %s",
			len(flapping), strings.Join(flapping, ", "))
	}
	return readinessCheckResult{Name: "tasks", Status: checkOK, Detail: detail}
}

// mostlyFailing reports a lane that fails more often than it succeeds and is
// still failing now -- broken, but in a way no existing rule can see.
//
// WHY THE EXISTING RULES MISS IT. unhealthyTask already fails a lane that
// alternates (three failures without two clean cycles in a row, pinned by
// TestReadinessFlappingLane). But a worker that finds NO WORK succeeds, so a
// lane that fails whenever there is work and succeeds whenever there is none
// has its streak reset by idleness and never trips that rule.
//
// Observed, and the reason this exists: with the sweep lane's GRANTs missing
// (fixed in migration 23) canonical-tron-sweep-reserve recorded 676 failures
// against 118 successes with consecutive_failures = 0 throughout, while /readyz
// reported "16 scheduled tasks heart-beating" and "money_lanes ok" and no
// deployment ever swept.
//
// A RATIO, not a recency test: a chain worker surviving the odd transient node
// error is normal and must not be named every cycle, but one failing most of
// its runs is not idle, it is broken. Both halves are required -- the ratio, so
// a lane that recovered is not reported forever by its own history, and a
// recent failure, so it is still in that state now.
//
// NOT A FAILURE, deliberately: pulling every replica over one chain worker is
// the outage checkMoneyLanes already declines to cause. This says it out loud
// on the endpoint an operator reads, so "working" and "failing most of the
// time" stop looking identical.
func mostlyFailing(row taskHealthRow) bool {
	if row.FailureAgeSeconds == nil || row.FailureCount <= row.SuccessCount {
		return false
	}
	// Still in it: within the last few cycles, so a lane that has since
	// recovered is not named forever by its own history.
	// Within the last few cycles: long enough that one blip does not latch,
	// short enough that a lane failing every cycle is always named.
	window := 3*row.CycleDelaySeconds + row.TimeoutSeconds
	if window < minimumHeartbeatBudget.Seconds() {
		window = minimumHeartbeatBudget.Seconds()
	}
	return *row.FailureAgeSeconds <= window
}

// unhealthyTask returns why this lane is not serving, or "" when it is.
func unhealthyTask(row taskHealthRow) string {
	if row.State == "running" && row.RunningSeconds > row.TimeoutSeconds+minimumHeartbeatBudget.Seconds() {
		// Past its own timeout and still claiming the cycle: the process that
		// started this run never came back to close it.
		return fmt.Sprintf("has been running %.0fs, past its %.0fs timeout",
			row.RunningSeconds, row.TimeoutSeconds)
	}
	if row.ConsecutiveFailures >= consecutiveFailureBudget {
		// The reason lives in task_health.last_error; not repeated on an
		// unauthenticated endpoint.
		return fmt.Sprintf("failed %d cycles without two clean cycles in a row (see task_health.last_error)",
			row.ConsecutiveFailures)
	}
	budget := 3*row.CycleDelaySeconds + row.TimeoutSeconds
	if budget < minimumHeartbeatBudget.Seconds() {
		budget = minimumHeartbeatBudget.Seconds()
	}
	if row.IdleSeconds > budget {
		return fmt.Sprintf("last heartbeat %.0fs ago, budget %.0fs", row.IdleSeconds, budget)
	}
	return ""
}

// logAndFail keeps the cause where an operator can read it and the leak out of
// the response.
func logAndFail(check, detail string, cause error) readinessCheckResult {
	applog.L().Error("readiness check failed",
		slog.String("check", check), slog.Any("err", cause))
	return readinessCheckResult{Name: check, Status: checkFailed, Detail: detail}
}

// checkMoneyLanes reports the enabled networks and whether any scanner halted.
// A halt is not un-ready: it is an operator state with its own runbook, and
// pulling every replica because one chain is frozen takes the API down
// without moving the chain forward.
func (p *readinessProbe) checkMoneyLanes(ctx context.Context) readinessCheckResult {
	// Checkpoint age is reported because the task check only proves the scanner
	// task ran; a node serving a stale head heart-beats perfectly and ingests nothing.
	var lanes struct {
		Halted    int64    `gorm:"column:halted"`
		OldestAge *float64 `gorm:"column:oldest_age"`
	}
	if err := p.db.WithContext(ctx).Raw(`
		SELECT count(*) FILTER (WHERE halted_at IS NOT NULL) AS halted,
		       max(extract(epoch FROM (clock_timestamp() - updated_at))) AS oldest_age
		  FROM chain_sync_checkpoints
	`).Scan(&lanes).Error; err != nil {
		return logAndFail("money_lanes", "scanner checkpoints are unreadable", err)
	}
	detail := "no chain is enabled"
	if len(p.lanes) > 0 {
		detail = "enabled: " + strings.Join(p.lanes, ", ")
	}
	if lanes.OldestAge != nil {
		detail += fmt.Sprintf("; oldest scanner checkpoint %.0fs old", *lanes.OldestAge)
	}
	if lanes.Halted > 0 {
		detail += fmt.Sprintf("; %d checkpoint(s) halted — see docs/runbooks/halted-chain-recovery.md",
			lanes.Halted)
	}
	return readinessCheckResult{Name: "money_lanes", Status: checkOK, Detail: detail}
}

// checkChains reports the chains that were configured and did not compose.
//
// It is deliberately checkFailed rather than a note: a configured chain that
// is not running is not a healthy deployment, and /readyz saying "degraded" is
// how an operator finds out before a user does. It does not restart anything
// -- the container's restart policy acts on the process exiting, not on the
// health status -- which is the whole point, because the lanes that DID
// compose keep settling money while this is red.
func (p *readinessProbe) checkChains() readinessCheckResult {
	if len(p.failures) == 0 {
		return readinessCheckResult{Name: "chains", Status: checkOK}
	}
	reasons := make([]string, 0, len(p.failures))
	for _, failure := range p.failures {
		reasons = append(reasons, fmt.Sprintf("%s: %v", failure.Chain, failure.Err))
	}
	sort.Strings(reasons)
	return readinessCheckResult{
		Name: "chains", Status: checkFailed,
		Detail: "configured but not composed, so nothing is watching them -- " +
			strings.Join(reasons, "; "),
	}
}
