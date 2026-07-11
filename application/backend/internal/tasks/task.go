package tasks

import (
	"context"
	"log/slog"
	"runtime/debug"
	"time"

	"github.com/go-co-op/gocron/v2"

	"fiatless/internal/applog"
)

type TaskFunc func(ctx context.Context) error

type Task struct {
	Name       string
	Timeout    time.Duration
	CycleDelay *time.Duration
	Do         TaskFunc
}

func Schedule(scheduler gocron.Scheduler, task Task) error {
	definition := gocron.OneTimeJob(gocron.OneTimeJobStartImmediately())
	options := []gocron.JobOption{gocron.WithName(task.Name)}
	if task.CycleDelay != nil {
		definition = gocron.DurationJob(*task.CycleDelay)
		options = append(options,
			gocron.WithStartAt(gocron.WithStartImmediately()),
			gocron.WithSingletonMode(gocron.LimitModeReschedule),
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
	defer func() {
		if rec := recover(); rec != nil {
			logger.Error("task panic recovered",
				slog.Any("panic", rec),
				slog.String("stack", string(debug.Stack())),
			)
		}
	}()

	logger.Info("task starting")
	if err := task.Do(ctx); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			logger.Warn("task stopped by context", slog.Any("err", err), slog.Any("context_err", ctxErr))
			return
		}
		logger.Error("task failed", slog.Any("err", err))
		return
	}
	logger.Info("task completed")
}
