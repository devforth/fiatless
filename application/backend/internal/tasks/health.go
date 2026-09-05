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

// maxTaskHealthError bounds a failure message: a heartbeat is a signal, not a
// log sink, and an unbounded provider error would write megabytes per retry.
const maxTaskHealthError = 2000

// healthDB is the process-wide handle scheduled tasks record their health
// into; package-level because runTask is reached through gocron, which carries
// no dependency of ours. Nil means heartbeats are not wired and tasks only log.
var healthDB atomic.Pointer[gorm.DB]

// runnerID identifies the writing process, for attribution only: the row is
// keyed by task name and shared across replicas.
var runnerID = defaultRunnerID()

// UseHeartbeats points every scheduled task's health record at db. Call it once
// during composition, before StartTasks.
func UseHeartbeats(db *gorm.DB) {
	healthDB.Store(db)
}

// recordsHealth says whether this task gets a durable row: only recurring
// lanes do. A one-shot per-wallet backfill would add a permanent row per
// wallet ever created; its durable evidence is history_backfill_jobs.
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
	// Every timestamp comes from statement_timestamp(), fixed for the statement:
	// clock_timestamp() advances during a statement, and with last_started_at
	// evaluated before created_at the row would fail ck_task_health_clock under
	// load and the lane would look dead while running. The app clock has no
	// standing because the readiness probe compares against the database's.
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

// recordTaskFinished closes this task's cycle with its outcome. Two successes
// in a row clear the consecutive-failure count that /readyz pages on; one does
// not, or a lane alternating pass and fail would never cross the budget.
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
	// gets here, and a cancelled context would leave the row stuck in 'running'.
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	// run_count is raised to cover this outcome: a start that failed to write
	// would otherwise leave outcomes outstripping runs, and ck_task_health_counts
	// would refuse every later write, wedging the heartbeat permanently.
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

// truncateTaskError renders a failure into a non-blank, bounded string; the
// CHECK refuses an empty message.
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
