package tasks

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"gorm.io/gorm"

	"fiatless/internal/applog"
)

const maxTaskHealthError = 2000

// Package-level: gocron calls runTask with none of our dependencies. Nil disables heartbeats.
var healthDB atomic.Pointer[gorm.DB]

// Attribution only: the row is keyed by task name and shared across replicas.
var runnerID = defaultRunnerID()

// Call once during composition, before StartTasks.
func UseHeartbeats(db *gorm.DB) {
	healthDB.Store(db)
}

// Recurring lanes only: one-shot per-wallet backfills would leave a permanent row per wallet.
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

// Errors are logged, never propagated: a heartbeat failure must not stop the lane.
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
	// statement_timestamp(), not clock_timestamp(): the latter moves mid-statement and trips ck_task_health_clock.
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

// Two successes in a row clear the failure streak; one would let an alternating lane never page.
// Limit: a lane failing one cycle in three is not caught.
func recordTaskFinished(ctx context.Context, task Task, taskErr error) {
	db := healthDB.Load()
	if db == nil || !recordsHealth(task) {
		return
	}
	// The task's context may already be cancelled; a cancelled write would leave the row 'running'.
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	// Raise run_count to cover this outcome, or a lost start write makes ck_task_health_counts refuse every later write.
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
	if errors.Is(taskErr, ErrContended) || errors.Is(taskErr, ErrBackingOff) {
		// The holder, or the next try, records the lane's outcome; this run only shows the process is alive.
		statement = `
		UPDATE task_health
		   SET state = CASE WHEN last_success_at IS NOT NULL
		                     AND (last_failure_at IS NULL OR last_success_at > last_failure_at) THEN 'succeeded'
		                    WHEN last_failure_at IS NOT NULL THEN 'failed'
		                    ELSE state END,
		       updated_at = statement_timestamp()
		 WHERE task_name = ?`
	} else if taskErr != nil {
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

// Non-blank, valid UTF-8 and NUL-free: the CHECK refuses an empty message, Postgres text the rest.
func truncateTaskError(taskErr error) string {
	message := strings.ReplaceAll(strings.ToValidUTF8(taskErr.Error(), "\uFFFD"), "\x00", "\uFFFD")
	if len(message) > maxTaskHealthError {
		cut := maxTaskHealthError
		for cut > 0 && !utf8.RuneStart(message[cut]) {
			cut--
		}
		message = message[:cut] + "… (truncated)"
	}
	for _, character := range message {
		if character != ' ' && character != '\t' && character != '\n' && character != '\r' {
			return message
		}
	}
	return fmt.Sprintf("%T with no message", taskErr)
}
