package app

import (
	"fmt"
	"log/slog"
	"runtime/debug"

	"fiatless/internal/app/chains"
	"fiatless/internal/applog"
	"fiatless/internal/tasks"
)

// StartTasks schedules the background jobs contributed by each enabled chain
// and starts the gocron scheduler.
//
// A chain opts into background work by implementing chains.TaskProvider; chains
// that don't simply contribute nothing.
func (a *App) StartTasks() error {
	for _, chain := range a.Chains {
		provider, ok := chain.(chains.TaskProvider)
		if !ok {
			continue
		}
		for _, task := range safeProviderTasks(provider) {
			if err := tasks.Schedule(a.Scheduler, task); err != nil {
				return fmt.Errorf("schedule task %s: %w", task.Name, err)
			}
		}
	}

	a.Scheduler.Start()
	return nil
}

func safeProviderTasks(provider chains.TaskProvider) (out []tasks.Task) {
	defer func() {
		if rec := recover(); rec != nil {
			applog.L().Error("task provider panic recovered",
				slog.Any("panic", rec),
				slog.String("stack", string(debug.Stack())),
			)
			out = nil
		}
	}()
	return provider.Tasks()
}
