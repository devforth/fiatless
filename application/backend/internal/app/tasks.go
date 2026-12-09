package app

import (
	"fmt"
	"strings"

	"github.com/devforth/fiatless/application/backend/internal/app/chains"
	"github.com/devforth/fiatless/application/backend/internal/tasks"
)

func (a *App) StartTasks() error {
	planned := append([]tasks.Task(nil), a.RatesTasks...)
	if a.WebhookDeliveryTask != nil {
		planned = append(planned, *a.WebhookDeliveryTask)
	}
	if a.WithdrawalExhaustionTask != nil {
		planned = append(planned, *a.WithdrawalExhaustionTask)
	}
	if a.Repositories != nil && len(a.Chains) > 0 {
		planned = append(planned, treasuryFreshnessTask(a.Repositories.DB, func() []chains.TreasuryFreshnessProbe {
			return chains.CollectTreasuryFreshness(a.Chains)
		}))
	}
	for _, chain := range a.Chains {
		provider, ok := chain.(chains.TaskProvider)
		if !ok {
			continue
		}
		provided := provider.Tasks()
		if validator, ok := chain.(chains.TaskSetValidator); ok {
			if err := validator.ValidateTasks(provided); err != nil {
				return fmt.Errorf("validate %s tasks: %w", chain.Name(), err)
			}
		}
		if len(provided) == 0 {
			return fmt.Errorf("load %s tasks: enabled task provider returned no tasks", chain.Name())
		}
		planned = append(planned, provided...)
	}
	if err := validatePlannedTasks(planned); err != nil {
		return err
	}
	for _, task := range planned {
		if err := tasks.Schedule(a.Scheduler, a.Repositories.DB, task); err != nil {
			return fmt.Errorf("schedule task %s: %w", task.Name, err)
		}
	}

	a.Scheduler.Start()
	return nil
}

func validatePlannedTasks(planned []tasks.Task) error {
	names := make(map[string]struct{}, len(planned))
	for index, task := range planned {
		name := strings.TrimSpace(task.Name)
		if name == "" || name != task.Name {
			return fmt.Errorf("validate task %d: non-blank canonical name is required", index)
		}
		if _, duplicate := names[name]; duplicate {
			return fmt.Errorf("validate task %q: duplicate task name", name)
		}
		if task.Do == nil {
			return fmt.Errorf("validate task %q: function is required", name)
		}
		if task.Timeout <= 0 {
			return fmt.Errorf("validate task %q: timeout must be positive", name)
		}
		if task.CycleDelay != nil && *task.CycleDelay <= 0 {
			return fmt.Errorf("validate task %q: cycle delay must be positive", name)
		}
		names[name] = struct{}{}
	}
	return nil
}
