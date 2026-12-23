package tasks

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"time"

	"github.com/go-co-op/gocron/v2"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/applog"
)

// /readyz gates only on tagged lanes; one-shot per-wallet work must not take a replica out of rotation.
const RecurringLaneTag = "recurring-lane"

type TaskFunc func(ctx context.Context) error

// A run that found the lane's lease or row held, by another replica or another task here: a heartbeat, neither a clean
// cycle nor a failure.
var ErrContended = errors.New("another replica or task holds this lane")

// A tick with no work due yet: a contended run's heartbeat, without its INFO line on every tick.
var ErrNotDue = fmt.Errorf("nothing is due yet: %w", ErrContended)

// A run that waited out its lane's pause before asking again what failed: a heartbeat too.
var ErrBackingOff = errors.New("the lane waits out its pause")

type Task struct {
	Name       string
	Timeout    time.Duration
	CycleDelay *time.Duration
	Do         TaskFunc
	// Optional jobs keep scheduling and health rows but do not gate readiness.
	Optional bool
	// Asked after a clean run: true starts the next run at once instead of after CycleDelay.
	Again func() bool
	// Again is asked after a failed run too: a lane whose failures are its items', each set aside while the rest goes on.
	AgainAfterFailure bool
}

// fast is for the loop holding a signed transaction or fee reservation against a freshness window.
func Pace(poll time.Duration) (slow, fast time.Duration) {
	fast = poll / 3
	if fast <= 0 {
		fast = poll
	}
	return poll, fast
}

// Each run records its heartbeat in heartbeats; nil records none.
func Schedule(scheduler gocron.Scheduler, heartbeats *gorm.DB, task Task) error {
	definition := gocron.OneTimeJob(gocron.OneTimeJobStartImmediately())
	options := []gocron.JobOption{gocron.WithName(task.Name)}
	if task.CycleDelay != nil {
		definition = gocron.DurationJob(*task.CycleDelay)
		options = append(options,
			gocron.WithStartAt(gocron.WithStartImmediately()),
			gocron.WithSingletonMode(gocron.LimitModeReschedule),
		)
		if !task.Optional {
			options = append(options, gocron.WithTags(RecurringLaneTag))
		}
	}

	_, err := scheduler.NewJob(
		definition,
		gocron.NewTask(func(ctx context.Context) { runTask(ctx, heartbeats, task) }),
		options...,
	)
	return err
}

// Each run keeps its own timeout and heartbeat, so a lane that runs again at once never looks hung.
func runTask(ctx context.Context, heartbeats *gorm.DB, task Task) {
	for (runOnce(ctx, heartbeats, task) || task.AgainAfterFailure) && task.Again != nil && ctx.Err() == nil &&
		task.Again() {
	}
}

type shutdownKey struct{}

// RunContext is a run's context: its timeout, under a parent whose end is the task's shutdown.
func RunContext(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithValue(parent, shutdownKey{}, parent), timeout)
}

// Lift moves ctx's deadline to deadline. The result still ends on a cancellation of ctx, and on its task's
// shutdown even one after ctx's own deadline, which ctx can no longer report.
func Lift(ctx context.Context, deadline time.Time) (context.Context, context.CancelFunc) {
	lifted, cancel := context.WithDeadline(context.WithoutCancel(ctx), deadline)
	stopRun := context.AfterFunc(ctx, func() {
		if errors.Is(ctx.Err(), context.Canceled) {
			cancel()
		}
	})
	stopShutdown := func() bool { return true }
	if shutdown, ok := ctx.Value(shutdownKey{}).(context.Context); ok {
		stopShutdown = context.AfterFunc(shutdown, cancel)
	}
	return lifted, func() { stopRun(); stopShutdown(); cancel() }
}

func runOnce(parent context.Context, heartbeats *gorm.DB, task Task) (succeeded bool) {
	logger := applog.L().With(slog.String("task", task.Name))
	ctx, cancel := RunContext(parent, task.Timeout)
	defer cancel()
	// Record panics too: a row left 'running' reads as a dead process.
	defer func() {
		if rec := recover(); rec != nil {
			logger.Error("task panic recovered",
				slog.Any("panic", rec),
				slog.String("stack", string(debug.Stack())),
			)
			recordTaskFinished(ctx, heartbeats, task, fmt.Errorf("task panic: %v", rec))
			succeeded = false
		}
	}()

	// DEBUG, which the api never prints: the heartbeat row records each run, and these lines were most of the log.
	logger.Debug("task starting")
	recordTaskStarted(ctx, heartbeats, task)
	if err := task.Do(ctx); err != nil {
		if errors.Is(err, ErrContended) {
			if errors.Is(err, ErrNotDue) {
				logger.Debug("task not due")
			} else {
				logger.Info("task contended", slog.Any("err", err))
			}
			recordTaskFinished(ctx, heartbeats, task, err)
			return false
		}
		if errors.Is(err, ErrBackingOff) {
			logger.Info("task backing off", slog.Any("err", err))
			recordTaskFinished(ctx, heartbeats, task, err)
			return false
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			logger.Warn("task stopped by context", slog.Any("err", err), slog.Any("context_err", ctxErr))
			// Cut by shutdown: a heartbeat with no outcome, as a contended run records, or quick restarts read as failures.
			if errors.Is(ctxErr, context.Canceled) {
				recordTaskFinished(ctx, heartbeats, task, ErrContended)
				return false
			}
			// A cycle its timeout cut is a failure, or a lane whose every run times out looks healthy.
			recordTaskFinished(ctx, heartbeats, task, fmt.Errorf("%w (context: %w)", err, ctxErr))
			return false
		}
		logger.Error("task failed", slog.Any("err", err))
		recordTaskFinished(ctx, heartbeats, task, err)
		return false
	}
	logger.Debug("task completed")
	recordTaskFinished(ctx, heartbeats, task, nil)
	return true
}
