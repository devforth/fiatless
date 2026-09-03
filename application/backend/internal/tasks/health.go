package tasks

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"sync/atomic"
	"time"

	"gorm.io/gorm"

	"fiatless/internal/applog"
)

// maxTaskHealthError bounds what a failure message may write. The column is
// TEXT, but a heartbeat is a signal, not a log sink: an unbounded provider
// error would let one bad cycle write megabytes on every retry.
const maxTaskHealthError = 2000

// healthDB is the process-wide database scheduled tasks record their health
// into. It is a package-level handle for the same reason applog's logger is:
// runTask is reached through gocron, which carries no dependency of ours, and
// threading a store through every chain module's task constructor would touch
// every lane to add one write that none of them owns.
//
// Nil means the deployment has not wired heartbeats. Tasks then run exactly as
// they did before — logging only — rather than failing.
var healthDB atomic.Pointer[gorm.DB]

// runnerID identifies the process that wrote a row. Attribution only: the row
// is keyed by task name and shared across replicas, because "is anything
// advancing this lane" is the question routing and alerting actually ask.
var runnerID = defaultRunnerID()

// UseHeartbeats points every scheduled task's health record at db. Call it once
// during composition, before StartTasks.
func UseHeartbeats(db *gorm.DB) {
	healthDB.Store(db)
}

// recordsHealth says whether this task gets a durable row. Only recurring
// lanes do.
//
// CreateWalletBackfillTask names a one-shot job per wallet ADDRESS and
// schedules it at runtime, so recording those would grow task_health by one
// permanent row per wallet ever created, and would spend the scrape's bounded
// series budget on backfills instead of on the scanner lanes it exists to
// watch. Their durable evidence is history_backfill_jobs, which the scrape
// already exports; a failed one is retried by the recurring sync lane.
func recordsHealth(task Task) bool {
	return task.CycleDelay != nil
}

func defaultRunnerID() string {
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "unknown-host"
	}
	return host + "/" + strconv.Itoa(os.Getpid())
}

// recordTaskStarted opens this task's cycle. Failure to record is logged and
// never propagated: a heartbeat that cannot be written must not stop the lane
// it describes from doing its work.
func recordTaskStarted(ctx context.Context, task Task) {
	db := healthDB.Load()
	if db == nil || !recordsHealth(task) {
		return
	}
	cycle := int(task.CycleDelay.Seconds())
	if cycle < 1 {
		cycle = 1
	}
	timeout := int(task.Timeout.Seconds())
	if timeout < 1 {
		timeout = 1
	}
	// Every timestamp comes from the database, and from statement_timestamp()
	// rather than clock_timestamp(). Two reasons, in order of how much they
	// hurt:
	//
	//	1. clock_timestamp() is volatile — it advances DURING a statement. This
	//	   INSERT names it three times, and the VALUES list evaluates
	//	   last_started_at before created_at, so under load the row is written
	//	   with last_started_at a microsecond BEFORE created_at and
	//	   ck_task_health_clock refuses the whole heartbeat. The lane then looks
	//	   dead to /readyz while it is running perfectly. statement_timestamp()
	//	   is fixed for the statement, so every column here agrees by
	//	   construction.
	//	2. The app clock has no standing: these values are compared against the
	//	   database's own clock by the readiness probe, and a container whose
	//	   clock drifts would report a live lane as stale.
	err := db.WithContext(ctx).Exec(`
		INSERT INTO task_health (
			task_name, state, cycle_delay_seconds, timeout_seconds, runner_id,
			last_started_at, run_count, created_at, updated_at
		) VALUES (?, 'running', ?, ?, ?, statement_timestamp(), 1,
		          statement_timestamp(), statement_timestamp())
		ON CONFLICT (task_name) DO UPDATE
		   SET state = 'running',
		       cycle_delay_seconds = EXCLUDED.cycle_delay_seconds,
		       timeout_seconds = EXCLUDED.timeout_seconds,
		       runner_id = EXCLUDED.runner_id,
		       last_started_at = statement_timestamp(),
		       run_count = task_health.run_count + 1,
		       updated_at = statement_timestamp()
	`, task.Name, cycle, timeout, runnerID).Error
	if err != nil {
		applog.L().Warn("task heartbeat not recorded",
			slog.String("task", task.Name), slog.Any("err", err))
	}
}

// recordTaskFinished closes this task's cycle with its outcome. A nil taskErr
// is a success. Two successes in a row clear the consecutive-failure count
// that /readyz pages on; one does not, because a lane alternating pass and
// fail would otherwise never cross the budget while doing half its work.
//
// ponytail: "two clean cycles" is the window the existing columns can express
// without a migration (ck_task_health_consecutive bounds the column by
// failure_count, so it cannot hold a score); a lane failing one cycle in three
// is not caught. A ring of recent outcomes would be, if that ever matters.
func recordTaskFinished(ctx context.Context, task Task, taskErr error) {
	db := healthDB.Load()
	if db == nil || !recordsHealth(task) {
		return
	}
	// The task's own context is cancelled by the time a timeout or a shutdown
	// gets here, and a cancelled context writes nothing — which would leave the
	// row stuck in 'running' for exactly the runs an operator most needs to see.
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	// run_count is raised to cover this outcome rather than left alone. A start
	// that failed to write — a connection blip, a paused database — would
	// otherwise leave outcomes outstripping runs, and ck_task_health_counts
	// would refuse THIS write and every later one, wedging the lane's heartbeat
	// permanently. A lane reported dead because its heartbeat is broken is the
	// same outage as a lane that is actually dead.
	statement := `
		UPDATE task_health
		   SET state = 'succeeded',
		       last_success_at = statement_timestamp(),
		       success_count = success_count + 1,
		       run_count = greatest(run_count, success_count + failure_count + 1),
		       -- SET reads the old row, so a newer last_success_at than
		       -- last_failure_at means the previous cycle also succeeded.
		       consecutive_failures = CASE
		           WHEN last_success_at IS NOT NULL
		            AND (last_failure_at IS NULL OR last_success_at > last_failure_at)
		           THEN 0
		           ELSE consecutive_failures
		       END,
		       updated_at = statement_timestamp()
		 WHERE task_name = ?`
	arguments := []any{task.Name}
	if taskErr != nil {
		statement = `
		UPDATE task_health
		   SET state = 'failed',
		       last_failure_at = statement_timestamp(),
		       last_error = ?,
		       failure_count = failure_count + 1,
		       run_count = greatest(run_count, success_count + failure_count + 1),
		       consecutive_failures = consecutive_failures + 1,
		       updated_at = statement_timestamp()
		 WHERE task_name = ?`
		arguments = []any{truncateTaskError(taskErr), task.Name}
	}
	if err := db.WithContext(writeCtx).Exec(statement, arguments...).Error; err != nil {
		applog.L().Warn("task heartbeat outcome not recorded",
			slog.String("task", task.Name), slog.Any("err", err))
	}
}

// truncateTaskError renders a failure into something the column will accept: a
// non-blank, bounded string. The CHECK refuses an empty message, so a panic
// value or an error that stringifies to nothing must still say something.
func truncateTaskError(taskErr error) string {
	message := taskErr.Error()
	if len(message) > maxTaskHealthError {
		message = message[:maxTaskHealthError] + "… (truncated)"
	}
	for _, character := range message {
		if character != ' ' && character != '\t' && character != '\n' && character != '\r' {
			return message
		}
	}
	return fmt.Sprintf("%T with no message", taskErr)
}
