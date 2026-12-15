package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-co-op/gocron/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"

	schemahead "github.com/devforth/fiatless/application/backend"
	"github.com/devforth/fiatless/application/backend/internal/app"
	"github.com/devforth/fiatless/application/backend/internal/app/chains"
	"github.com/devforth/fiatless/application/backend/internal/applog"
	chainbitcoin "github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin"
	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/evm/runtimeconfig"
	chainsolana "github.com/devforth/fiatless/application/backend/internal/chainsync/solana"
	chaintron "github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	chainxrpl "github.com/devforth/fiatless/application/backend/internal/chainsync/xrpl"
	"github.com/devforth/fiatless/application/backend/internal/migrate"
	sweep_routes "github.com/devforth/fiatless/application/backend/internal/routes/sweeps"
	"github.com/devforth/fiatless/application/backend/internal/tasks"
)

// The body is unauthenticated: never echo a database or provider error (a node URL can carry a key); log it.
// starting is un-ready with nothing wrong, degraded is un-ready and paged; both answer 503.
const (
	readinessReady    = "ready"
	readinessStarting = "starting"
	readinessDegraded = "degraded"

	checkOK       = "ok"
	checkStarting = "starting"
	checkFailed   = "failed"
)

// A floor, so one slow query does not flap a short-cycle task.
const minimumHeartbeatBudget = 60 * time.Second

// What a refusal quotes of the database driver, of a URL (a key can ride in it) or of user info; the log line that
// recorded the refusal keeps all of it.
var (
	driverConnectText   = regexp.MustCompile("(?s)failed to connect to `.*")
	driverStatementText = regexp.MustCompile(`(?s)(?:ERROR|FATAL|PANIC): .*?\(SQLSTATE ([0-9A-Z]{5})\)`)
	quotedURL           = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://[^\s"'<>]+`)
	quotedUserInfo      = regexp.MustCompile(`[^\s"'<>/@]+@`)
)

// Only the refusal's own words reach the unauthenticated body.
func publicText(text string) string {
	text = driverConnectText.ReplaceAllString(text, "the database connection failed (its text is in the api log)")
	text = driverStatementText.ReplaceAllString(text, "database error $1 (its text is in the api log)")
	text = quotedURL.ReplaceAllString(text, "<a URL, in the api log>")
	return quotedUserInfo.ReplaceAllString(text, "<user info, in the api log>@")
}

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

// Any failure wins over starting: degraded is what an operator must see.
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

var requiredSchemaCapabilities = []struct {
	name  string
	query string
}{
	{"evm nonce lanes", `
		SELECT nonce_state_id, blockchain_id, address, owner_kind, owner_id
		  FROM public.active_evm_nonce_lanes LIMIT 0`},
	{"replayable webhook deliveries", `
		SELECT id, replay_generation, replayed_from_delivery_id
		  FROM public.webhook_deliveries LIMIT 0`},
	{"persistent task health", `
		SELECT task_name, state, last_success_at, consecutive_failures
		  FROM public.task_health LIMIT 0`},
}

type readinessProbe struct {
	db        *gorm.DB
	scheduler gocron.Scheduler
	lanes     []string
	// The networks this process runs, and those of them whose payouts spend only what their sweeps bring in.
	networks, needAutoSweep []uuid.UUID
	// Failed chains are absent from a.Chains, which looks like never configured; carried here so it is not silent.
	leftOut func() app.Waiting
	// Asked on every request: a node's missing trace method can be learned at run time.
	gaps           []chains.CoverageGapReporter
	sweepSkips     []chains.SweepSkipReporter
	halts          []chains.TreasuryHaltReporter
	recoveryLogged atomic.Bool
}

// Bitcoin's, Solana's, Tron's and XRPL's node waits, told under ScannerBehindHead rather than on the EVM nodes page.
var scannerBehindHeadWaits = []string{
	chainbitcoin.NodeResponseTooLarge, chainbitcoin.NodeBlockUnproven, chainsolana.NodeHistoryUnavailable,
	chainsolana.NodeResponseTooLarge, chainsolana.NodeAnswerMalformed, chainsolana.NodeSlowerThanLease,
	chainsolana.NodeHeightDiscontinuous,
	chaintron.NodeResponseTooLarge, chaintron.NodeInfoUnlisted, chaintron.NodeListUnrooted, chaintron.NodeInfosUnkept,
	chaintron.NodePlanLimited, chaintron.NodeLogsUnconfigured, chaintron.NodeLogsUnmatched, chaintron.NodeLogsBehind,
	chaintron.NodeLogsTooMany, chaintron.NodeSlowerThanLease, chainxrpl.NodeResponseTooLarge,
}

// A scanner waiting on one of these retries its block every cycle until an operator changes the node.
var nodeWaitReasons = append([]string{
	chainevm.NodeStateUnavailable, chainevm.NodeNoTraceMethod, chainevm.NodeTraceRefused, chainevm.NodeSlowerThanRun,
	chainevm.NodeHistoryUnavailable, chainevm.NodeTraceFailed, chainevm.NodeResponseTooLarge,
}, scannerBehindHeadWaits...)

func newReadinessProbe(a *app.App) readinessCheck {
	probe := &readinessProbe{}
	if a != nil {
		probe.db = appDatabase(a)
		probe.scheduler = a.Scheduler
		for _, chain := range a.Chains {
			probe.lanes = append(probe.lanes, chain.Name())
			if reporter, ok := chain.(chains.CoverageGapReporter); ok {
				probe.gaps = append(probe.gaps, reporter)
			}
			if reporter, ok := chain.(chains.SweepSkipReporter); ok {
				probe.sweepSkips = append(probe.sweepSkips, reporter)
			}
			if reporter, ok := chain.(chains.TreasuryHaltReporter); ok {
				probe.halts = append(probe.halts, reporter)
			}
		}
		for network, opener := range chains.CollectSweepSessionOpeners(a.Chains) {
			if sweep_routes.PayoutsNeedAutoSweep(opener) {
				probe.needAutoSweep = append(probe.needAutoSweep, network)
			}
		}
		sort.Strings(probe.lanes)
		probe.networks = chains.EnabledBlockchainIDs(a.Chains)
		probe.leftOut = a.LeftOut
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
		report.Status = report.aggregate()
		return report
	}
	report.Checks = append(report.Checks,
		p.checkSchema(ctx),
		p.checkChains(ctx),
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

type schemaMigrationsRow struct {
	Version uint64 `gorm:"column:version"`
	Dirty   bool   `gorm:"column:dirty"`
}

func (p *readinessProbe) checkSchema(ctx context.Context) readinessCheckResult {
	for _, capability := range requiredSchemaCapabilities {
		var rows int
		statement := fmt.Sprintf("SELECT count(*) FROM (%s) AS required_schema", capability.query)
		if err := p.db.WithContext(ctx).Raw(statement).Scan(&rows).Error; err != nil {
			// Class 42 names an object the schema lacks, 42501 a grant the role lacks; a timeout or a dropped
			// connection says nothing of the schema.
			var refused *pgconn.PgError
			if errors.As(err, &refused) && refused.Code == "42501" {
				return logAndFail("schema", capability.name+" may not be read by the role the api connects as: "+
					"connect as fiatless_runtime (DATABASE_USER), which the migrations grant it to, or restore the "+
					"database with its grants (https://devforth.github.io/fiatless/operate/run/backups-and-recovery#restoring-fiatless, step 2)", err)
			}
			if errors.As(err, &refused) && strings.HasPrefix(refused.Code, "42") {
				return logAndFail("schema", capability.name+" is missing", err)
			}
			return logAndFail("schema", "the "+capability.name+" check failed before it could answer (the api log "+
				"names why); the next answer checks again", err)
		}
	}
	// Ask the catalog first: the table is absent when migrate did not apply the schema (tests), and naming it errors.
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
	drift, err := definitionDrift(ctx, p.db)
	if err != nil {
		return logAndFail("schema", "the applied functions, views and triggers are unreadable", err)
	}
	if drift.Refuses() {
		return readinessCheckResult{
			Name: "schema", Status: checkFailed,
			Detail: "the database's functions, views and triggers are not this binary's (" + drift.String() +
				"): run this release's fiatless migrate",
		}
	}
	detail := fmt.Sprintf("%d required capabilities present", len(requiredSchemaCapabilities))
	if len(drift.Unknown) > 0 {
		detail += "; definitions this binary does not ship: " + strings.Join(drift.Unknown, ", ")
	}
	return readinessCheckResult{Name: "schema", Status: checkOK, Detail: detail}
}

// The migrations this binary ships, read once.
var shippedSchema = sync.OnceValues(func() (migrate.Set, error) { return migrate.Load(schemahead.Migrations) })

func definitionDrift(ctx context.Context, db *gorm.DB) (migrate.Drift, error) {
	shipped, err := shippedSchema()
	if err != nil {
		return migrate.Drift{}, err
	}
	pool, err := db.DB()
	if err != nil {
		return migrate.Drift{}, err
	}
	return shipped.Check(ctx, pool)
}

// Elapsed times come from the database: a drifting container clock would call a live lane stale.
type taskHealthRow struct {
	TaskName            string  `gorm:"column:task_name"`
	State               string  `gorm:"column:state"`
	CycleDelaySeconds   float64 `gorm:"column:cycle_delay_seconds"`
	TimeoutSeconds      float64 `gorm:"column:timeout_seconds"`
	IdleSeconds         float64 `gorm:"column:idle_seconds"`
	RunningSeconds      float64 `gorm:"column:running_seconds"`
	ConsecutiveFailures int     `gorm:"column:consecutive_failures"`
	// NULL for a lane that never failed, hence a pointer: 0 would read as "failed just now".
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
	// Lanes only: one-shot per-wallet backfills have no heartbeat row and would un-ready the replica.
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

// A worker that finds no work succeeds, so a lane failing whenever there is work never trips the streak rule.
// Reported, not failed: pulling every replica over one chain worker is the outage checkMoneyLanes avoids.
func mostlyFailing(row taskHealthRow) bool {
	if row.FailureAgeSeconds == nil || row.FailureCount <= row.SuccessCount {
		return false
	}
	// Recent: long enough that one blip does not latch, short enough that a lane failing every cycle is named.
	window := 3*row.CycleDelaySeconds + row.TimeoutSeconds
	if window < minimumHeartbeatBudget.Seconds() {
		window = minimumHeartbeatBudget.Seconds()
	}
	return *row.FailureAgeSeconds <= window
}

func unhealthyTask(row taskHealthRow) string {
	if row.State == "running" && row.RunningSeconds > row.TimeoutSeconds+minimumHeartbeatBudget.Seconds() {
		return fmt.Sprintf("has been running %.0fs, past its %.0fs timeout",
			row.RunningSeconds, row.TimeoutSeconds)
	}
	if row.ConsecutiveFailures >= consecutiveFailureBudget {
		// The reason lives in task_health.last_error; never repeated on this unauthenticated endpoint.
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

func logAndFail(check, detail string, cause error) readinessCheckResult {
	applog.L().Error("readiness check failed",
		slog.String("check", check), slog.Any("err", cause))
	return readinessCheckResult{Name: check, Status: checkFailed, Detail: detail}
}

// A halt is not un-ready: pulling every replica over one frozen chain takes the API down for nothing.
func (p *readinessProbe) checkMoneyLanes(ctx context.Context) readinessCheckResult {
	// The task check only proves the scanner ran; a node serving a stale head heart-beats and ingests nothing.
	var lanes struct {
		Halted    int64    `gorm:"column:halted"`
		OldestAge *float64 `gorm:"column:oldest_age"`
	}
	// A retired network (its family inactive) scans no more: its checkpoint only ages.
	if err := p.db.WithContext(ctx).Raw(`
		SELECT count(*) FILTER (WHERE checkpoint.halted_at IS NOT NULL) AS halted,
		       max(extract(epoch FROM (clock_timestamp() -
		           coalesce(checkpoint.last_successful_scan_at, checkpoint.created_at)))) AS oldest_age
		  FROM chain_sync_checkpoints AS checkpoint
		  JOIN blockchains AS network ON network.id = checkpoint.blockchain_id
		  JOIN chains AS family ON family.id = network.chain_id
		 WHERE family.is_active
	`).Scan(&lanes).Error; err != nil {
		return logAndFail("money_lanes", "scanner checkpoints are unreadable", err)
	}
	detail := "no chain is enabled"
	if len(p.lanes) > 0 {
		detail = "enabled: " + strings.Join(p.lanes, ", ")
	}
	if lanes.OldestAge != nil {
		detail += fmt.Sprintf("; oldest scanner checkpoint %.0fs since its last successful step", *lanes.OldestAge)
	}
	if lanes.Halted > 0 {
		var halts []string
		if err := p.db.WithContext(ctx).Raw(`
			SELECT network.name || ' (' || checkpoint.halt_reason || ')'
			  FROM chain_sync_checkpoints AS checkpoint
			  JOIN blockchains AS network ON network.id = checkpoint.blockchain_id
			  JOIN chains AS family ON family.id = network.chain_id
			 WHERE family.is_active AND checkpoint.halted_at IS NOT NULL
			 ORDER BY network.name, checkpoint.stream
		`).Scan(&halts).Error; err != nil {
			return logAndFail("money_lanes", "scanner checkpoints are unreadable", err)
		}
		detail += fmt.Sprintf("; %d checkpoint(s) halted: %s — see https://devforth.github.io/fiatless/operate/incidents/halted-scanner",
			lanes.Halted, strings.Join(halts, ", "))
	}
	var waiting []struct {
		Name   string `gorm:"column:name"`
		Reason string `gorm:"column:reason"`
	}
	if err := p.db.WithContext(ctx).Raw(`
		SELECT blockchain.name, checkpoint.last_error AS reason
		  FROM chain_sync_checkpoints AS checkpoint
		  JOIN blockchains AS blockchain ON blockchain.id = checkpoint.blockchain_id
		  JOIN chains AS family ON family.id = blockchain.chain_id
		 WHERE checkpoint.last_error IN (?) AND family.is_active
		 ORDER BY blockchain.name
	`, nodeWaitReasons).Scan(&waiting).Error; err != nil {
		return logAndFail("money_lanes", "scanner checkpoints are unreadable", err)
	}
	if len(waiting) > 0 {
		named := make([]string, 0, len(waiting))
		slow, evm, other := false, false, false
		for _, lane := range waiting {
			named = append(named, fmt.Sprintf("%s (%s)", lane.Name, lane.Reason))
			slow = slow || lane.Reason == chainevm.NodeSlowerThanRun
			if slices.Contains(scannerBehindHeadWaits, lane.Reason) {
				other = true
			} else {
				evm = true
			}
		}
		var runbooks []string
		if evm {
			runbooks = append(runbooks, "https://devforth.github.io/fiatless/operate/connect/evm-nodes#waiting-on-the-node")
		}
		if other {
			runbooks = append(runbooks, "https://devforth.github.io/fiatless/operate/alerts/scanners#scannerbehindhead")
		}
		detail += "; waiting on a node that cannot serve their next block: " + strings.Join(named, ", ") +
			" — see " + strings.Join(runbooks, " and ")
		if slow {
			detail += fmt.Sprintf("; %s: no block finished inside the live scanner's %s run, so its node must "+
				"answer a block, its receipts and its trace together well inside that, on BSC each well under %s "+
				"(https://devforth.github.io/fiatless/operate/install/launch-checklist#nodes)", chainevm.NodeSlowerThanRun,
				runtimeconfig.DefaultScannerDrainTimeout, runtimeconfig.BSCNodeCallBound)
		}
	}
	// Ready, as a halt is: a recovery holds new money work until an operator accepts it, named here.
	var recovery struct {
		Held  bool   `gorm:"column:held"`
		Cause string `gorm:"column:cause"`
	}
	if err := p.db.WithContext(ctx).Raw(`
		SELECT public.recovery_hold_open() AS held,
		       COALESCE((SELECT cause FROM recovery_holds WHERE accepted_at IS NULL), 'database_identity_changed') AS cause
	`).Scan(&recovery).Error; err != nil {
		return logAndFail("money_lanes", "the recovery hold is unreadable", err)
	}
	if recovery.Held {
		detail += "; a point-in-time recovery (" + recovery.Cause + ") holds every payout, sweep and new deposit " +
			"address until an operator accepts it: run fiatless recovery-status"
	}
	// Logged once per hold: a restore in place or a failover holds the lanes with no restart to say so.
	if p.recoveryLogged.Swap(recovery.Held) != recovery.Held && recovery.Held {
		applog.L().Error("a point-in-time recovery holds every payout, sweep and new deposit address until an "+
			"operator accepts it: run fiatless recovery-status", "cause", recovery.Cause)
	}
	// The switch refuses to go off under payouts; this one was off before they were turned on.
	var unswept []string
	if err := p.db.WithContext(ctx).Raw(`
		SELECT network.name
		  FROM chain_sweep_switches AS auto_sweep
		  JOIN blockchains AS network ON network.id = auto_sweep.blockchain_id
		 WHERE NOT auto_sweep.enabled AND network.id IN ?
		 ORDER BY network.name
	`, p.needAutoSweep).Scan(&unswept).Error; err != nil {
		return logAndFail("money_lanes", "the networks' Auto sweep is unreadable", err)
	}
	if len(unswept) > 0 {
		detail += "; payouts spend the treasury, so deposits must reach it: turn Auto sweep on for " +
			strings.Join(unswept, ", ")
	}
	var skipped []string
	for _, reporter := range p.sweepSkips {
		for _, skip := range reporter.SkippedSweeps() {
			skipped = append(skipped, publicText(skip))
		}
	}
	if len(skipped) > 0 {
		detail += "; sweeping nothing on these networks until you fix each and recreate the api: " +
			strings.Join(skipped, "; ")
	}
	var halted []string
	for _, reporter := range p.halts {
		for _, halt := range reporter.TreasuryHalts() {
			halted = append(halted, fmt.Sprintf("network %s is bound to treasury %s, and this seed derives %s",
				halt.Network, halt.Bound, halt.Derived))
		}
	}
	if len(halted) > 0 {
		sort.Strings(halted)
		detail += "; halted by a treasury binding this seed does not derive, each credits only the addresses it " +
			"knows and issues no deposit address, payout or sweep until the seed that derives its bound treasury " +
			"returns: " + strings.Join(halted, "; ") + " -- see " +
			"https://devforth.github.io/fiatless/operate/security/custody#a-start-on-another-seed-halts-the-network"
	}
	return readinessCheckResult{Name: "money_lanes", Status: checkOK, Detail: detail}
}

// Failed on purpose: restart policies act on exit, not health, so the composed lanes keep settling meanwhile.
// A coverage gap alone is not un-ready: the network still credits everything else.
func (p *readinessProbe) checkChains(ctx context.Context) readinessCheckResult {
	var gaps []string
	for _, reporter := range p.gaps {
		gaps = append(gaps, reporter.CoverageGaps()...)
	}
	sort.Strings(gaps)
	var waiting app.Waiting
	if p.leftOut != nil {
		waiting = p.leftOut()
	}
	unwatched, err := p.unwatchedNetworks(ctx, waiting.Failures)
	if err != nil {
		return logAndFail("chains", "scanner checkpoints are unreadable", err)
	}
	var parts []string
	if len(waiting.Failures) > 0 {
		reasons := make([]string, 0, len(waiting.Failures))
		for _, failure := range waiting.Failures {
			reasons = append(reasons, failure.Chain+": "+publicText(fmt.Sprint(failure.Err)))
		}
		sort.Strings(reasons)
		detail := "configured but not composed, so nothing is watching them"
		if !waiting.NextAttempt.IsZero() {
			detail += fmt.Sprintf("; next composition attempt at %s (%d so far), and the process restarts once one composes",
				waiting.NextAttempt.UTC().Format(time.RFC3339), waiting.Attempts)
		}
		parts = append(parts, detail+" -- "+strings.Join(reasons, "; "))
	}
	if len(unwatched) > 0 {
		parts = append(parts, "scanned before but not run here, so their deposits are not being watched -- "+
			strings.Join(unwatched, ", ")+"; configure each and recreate the api with the new environment, or retire "+
			"it -- see https://devforth.github.io/fiatless/operate/install/deploy#a-network-nothing-runs")
	}
	if len(gaps) > 0 {
		parts = append(parts, "composed with gaps -- "+strings.Join(gaps, "; "))
	}
	status := checkOK
	if len(waiting.Failures) > 0 || len(unwatched) > 0 {
		status = checkFailed
	}
	return readinessCheckResult{Name: "chains", Status: status, Detail: strings.Join(parts, "; ")}
}

// A restore without its secrets composes nothing and fails nothing: the checkpoints remember what ran here.
// An inactive family is one an operator retired.
func (p *readinessProbe) unwatchedNetworks(ctx context.Context, failures []app.ChainFailure) ([]string, error) {
	var scanned []struct {
		ID      uuid.UUID `gorm:"column:id"`
		Name    string    `gorm:"column:name"`
		Network string    `gorm:"column:network"`
	}
	if err := p.db.WithContext(ctx).Raw(`
		SELECT DISTINCT network.id, network.name, network.network
		  FROM chain_sync_checkpoints AS checkpoint
		  JOIN blockchains AS network ON network.id = checkpoint.blockchain_id
		  JOIN chains AS family ON family.id = network.chain_id
		 WHERE family.is_active
		 ORDER BY network.name, network.network, network.id
	`).Scan(&scanned).Error; err != nil {
		return nil, err
	}
	known := slices.Clone(p.networks)
	for _, failure := range failures {
		known = append(known, failure.Networks...)
	}
	var unwatched []string
	for _, network := range scanned {
		if !slices.Contains(known, network.ID) {
			unwatched = append(unwatched, fmt.Sprintf("%s %s (%s)", network.Name, network.Network, network.ID))
		}
	}
	return unwatched, nil
}
