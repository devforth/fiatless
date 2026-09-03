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

// Readiness answers one question honestly: may an orchestrator send this
// process traffic right now?
//
// The previous answer was "the database accepts a connection and a
// migration-26 view resolves", which a replica whose scanner task had been dead
// for an hour passed without hesitation. What follows checks the four things
// that actually decide whether this process is serving:
//
//	database    — the pool answers.
//	schema      — the contracts this binary compiles against exist, the
//	              migration stream is not stopped half-applied, and its
//	              recorded version is the one this binary was built from.
//	tasks       — every recurring lane this process scheduled is heart-beating
//	              into task_health, has not been failing every cycle, and is not
//	              wedged inside a run past its own timeout.
//	money_lanes — which networks are enabled, and whether any scanner is halted.
//
// The body is UNAUTHENTICATED — only /api/v1 is gated — so it carries facts
// this process composed itself: check names, counts, lane names, capability
// names. It never echoes a database or provider error string. Those routinely
// contain the node endpoint, and a node endpoint routinely contains an API key
// in its path; the underlying error is logged instead, where an operator with
// access to the logs can read it.
//
// The three answers are distinct on purpose. `starting` is a process whose
// lanes have not completed a first cycle yet — un-ready, but nothing is wrong.
// `degraded` is a process whose lanes stopped — un-ready, and someone is paged.
// `ready` is neither. Both un-ready answers are 503; the body says which, and
// names the check that decided.
const (
	readinessReady    = "ready"
	readinessStarting = "starting"
	readinessDegraded = "degraded"

	checkOK       = "ok"
	checkStarting = "starting"
	checkFailed   = "failed"
)

// minimumHeartbeatBudget floors the staleness allowance. A task on a one-second
// cycle would otherwise be judged stale by a probe that raced a single slow
// query, and a flapping readiness probe is worse than a slow one.
const minimumHeartbeatBudget = 60 * time.Second

// consecutiveFailureBudget is how many failed cycles without two clean cycles
// in a row make a lane un-ready (internal/tasks/health.go writes the count). A
// task that fails every cycle heart-beats perfectly and does no work at all;
// freshness alone would call that healthy, and a plain reset-on-success count
// called a lane failing every other cycle healthy too.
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

// aggregate collapses the checks into the reported state. Any failure wins over
// any starting: a process can be both starting a new lane and degraded on an
// old one, and the degraded answer is the one an operator must see.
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

// requiredSchemaCapabilities names, per migration, a contract this binary
// depends on. Each probe reads structure only — no money data, no rows.
//
// The point is the newest entry. A deployment that stopped upgrading at
// migration 26 satisfied the old single probe perfectly while missing every
// table the running code writes to.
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

// readinessProbe holds what the handler needs to answer from real state. The
// scheduler is consulted per request rather than snapshotted, so a lane removed
// or added after startup is reflected in the answer.
type readinessProbe struct {
	db        *gorm.DB
	scheduler gocron.Scheduler
	lanes     []string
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
		// Every remaining check reads the same connection. Running them would
		// produce four copies of one message and hide which check is first.
		report.Status = report.aggregate()
		return report
	}
	report.Checks = append(report.Checks,
		p.checkSchema(ctx),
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

// schemaMigrationsRow is one row of golang-migrate's own bookkeeping table.
// It holds exactly one row in every real deployment; scanned as a slice
// because the query below runs only after confirming the table exists, and
// this code must not assume a row is in it.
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
	// golang-migrate marks the stream dirty when a migration failed part-way,
	// and records the version it last completed. Serving from a half-applied
	// schema, or a whole version behind or ahead of the one this binary was
	// built from, is how one version number ends up meaning two different
	// databases -- schemahead.Version is embedded from the same migration
	// source that shipped in this image, not read from a path an operator
	// could point somewhere else (see application/deploy/production/compose.yml,
	// where `migrate` applies from a bind-mounted directory, not the image).
	//
	// The catalog is asked first because the table is absent when the schema
	// was applied by something other than `migrate` — tests do exactly that —
	// and naming an absent relation in a query is a parse error, not a NULL.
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
// measured by the database. The app's clock has no standing here: a container
// whose clock drifts would report a live lane as stale.
type taskHealthRow struct {
	TaskName            string  `gorm:"column:task_name"`
	State               string  `gorm:"column:state"`
	CycleDelaySeconds   float64 `gorm:"column:cycle_delay_seconds"`
	TimeoutSeconds      float64 `gorm:"column:timeout_seconds"`
	IdleSeconds         float64 `gorm:"column:idle_seconds"`
	RunningSeconds      float64 `gorm:"column:running_seconds"`
	ConsecutiveFailures int     `gorm:"column:consecutive_failures"`
}

func (p *readinessProbe) checkTasks(ctx context.Context) readinessCheckResult {
	if p.scheduler == nil {
		// Fail closed. A composition that reached the HTTP layer without a
		// scheduler has no lane running at all, and reporting that as "nothing
		// to check" is exactly the dishonest answer this replaces.
		return readinessCheckResult{
			Name: "tasks", Status: checkFailed, Detail: "no task scheduler is wired",
		}
	}
	// Lanes only. A one-shot per-wallet backfill is also a scheduled job, and
	// counting it here would take the replica out of rotation for the duration
	// of every wallet creation — it has no heartbeat row until it starts, and
	// deliberately never gets one (see internal/tasks/health.go).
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

	var failures, waiting []string
	for _, name := range scheduled {
		row, recorded := health[name]
		if !recorded {
			waiting = append(waiting, name)
			continue
		}
		if detail := unhealthyTask(row); detail != "" {
			failures = append(failures, name+" "+detail)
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
	return readinessCheckResult{
		Name: "tasks", Status: checkOK,
		Detail: fmt.Sprintf("%d scheduled tasks heart-beating", len(scheduled)),
	}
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
		// The reason lives in task_health.last_error, one query away, and is not
		// repeated here: it is provider text on an unauthenticated endpoint.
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

// checkMoneyLanes reports which networks this process actually enabled and
// whether any scanner has halted itself. A halt is deliberately NOT un-ready:
// it is an operator state with its own runbook, and pulling every replica out
// of rotation because one chain is frozen takes the API down without moving the
// chain forward. It is reported so the answer is never silent.
func (p *readinessProbe) checkMoneyLanes(ctx context.Context) readinessCheckResult {
	// Scanner freshness is reported alongside the halt count because the lane
	// check above only proves the scanner TASK ran. A task that runs on schedule
	// against a node serving a stale head heart-beats perfectly and ingests
	// nothing, and the checkpoint age is the only place that shows.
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
