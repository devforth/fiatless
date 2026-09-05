package tasks

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"
	"time"

	"github.com/go-co-op/gocron/v2"

	"fiatless/internal/applog"
)

// RecurringLaneTag marks the scheduled jobs that are lanes: a recurring cycle
// whose silence is an outage. /readyz reads it off the live scheduler to
// separate them from one-shot per-wallet work, which is scheduled at runtime,
// unbounded in number, and recovered by the recurring sync when it fails.
//
// Without the distinction, creating a wallet would put the replica out of
// rotation for the duration of its backfill.
const RecurringLaneTag = "recurring-lane"

type TaskFunc func(ctx context.Context) error

type Task struct {
	Name       string
	Timeout    time.Duration
	CycleDelay *time.Duration
	Do         TaskFunc
}

// MaximumPollInterval bounds a lane's one cadence knob: past a day a lane is
// indistinguishable from a dead one.
const MaximumPollInterval = 24 * time.Hour

// ValidatePollInterval refuses the cadence a lane cannot run on. Zero is a
// tight loop; the refusal names the variable the operator has to change.
func ValidatePollInterval(name string, poll time.Duration) error {
	if poll <= 0 || poll > MaximumPollInterval {
		return fmt.Errorf("%s must be positive and no greater than %s", name, MaximumPollInterval)
	}
	return nil
}

// Pace splits a lane's one poll interval into the cadence of the loops that
// only read the database and the faster cadence of the loop that holds a
// signed transaction or a fee reservation against a freshness window.
func Pace(poll time.Duration) (slow, fast time.Duration) {
	fast = poll / 3
	if fast <= 0 {
		fast = poll
	}
	return poll, fast
}

func Schedule(scheduler gocron.Scheduler, task Task) error {
	definition := gocron.OneTimeJob(gocron.OneTimeJobStartImmediately())
	options := []gocron.JobOption{gocron.WithName(task.Name)}
	if task.CycleDelay != nil {
		definition = gocron.DurationJob(*task.CycleDelay)
		options = append(options,
			gocron.WithStartAt(gocron.WithStartImmediately()),
			gocron.WithSingletonMode(gocron.LimitModeReschedule),
			gocron.WithTags(RecurringLaneTag),
		)
	}

	_, err := scheduler.NewJob(
		definition,
		gocron.NewTask(runTask, task),
		options...,
	)
	return err
}

func runTask(ctx context.Context, task Task) {
	logger := applog.L().With(slog.String("task", task.Name))
	ctx, cancel := context.WithTimeout(ctx, task.Timeout)
	defer cancel()
	// A panic is an outcome like any other, and the one an operator is least
	// likely to have a log line for. Recording it here rather than in the body
	// below means every exit from this function leaves the row terminal; a row
	// left in 'running' means the process died, which is what /readyz reads it
	// as.
	defer func() {
		if rec := recover(); rec != nil {
			logger.Error("task panic recovered",
				slog.Any("panic", rec),
				slog.String("stack", string(debug.Stack())),
			)
			recordTaskFinished(ctx, task, fmt.Errorf("task panic: %v", rec))
		}
	}()

	logger.Info("task starting")
	recordTaskStarted(ctx, task)
	if err := task.Do(ctx); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			logger.Warn("task stopped by context", slog.Any("err", err), slog.Any("context_err", ctxErr))
			// A cycle cut short by its own timeout or by shutdown is still a
			// cycle that did not complete. Reporting it as success would hide a
			// lane whose every run times out.
			recordTaskFinished(ctx, task, fmt.Errorf("%w (context: %w)", err, ctxErr))
			return
		}
		logger.Error("task failed", slog.Any("err", err))
		recordTaskFinished(ctx, task, err)
		return
	}
	logger.Info("task completed")
	recordTaskFinished(ctx, task, nil)
}
