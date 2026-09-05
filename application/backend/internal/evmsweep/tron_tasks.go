package evmsweep

import (
	"time"

	"fiatless/internal/tasks"
)

// TronSweepTaskConfig is the deployment-owned part of the sweep lane: the
// switch and one cadence. The worker bounds are the shared account-model
// constants (accountLaneTasks).
type TronSweepTaskConfig struct {
	// Enabled gates Tron sweeping. Default off, like every money path.
	Enabled bool `env:"TRON_SWEEP_ENABLED, default=false"`
	// PollInterval paces the database-only loops, including the expiry loop;
	// reservation and broadcast run at a third of it.
	PollInterval time.Duration `env:"TRON_SWEEP_POLL_INTERVAL, default=30s"`
}

// WorkerConfig projects the shared bounds onto the worker's own, so the two
// cannot drift apart at the call site.
func (config TronSweepTaskConfig) WorkerConfig() TronSweepWorkerConfig {
	return TronSweepWorkerConfig{
		Owner:            "fiatless-tron-sweep",
		LeaseDuration:    accountSweepLeaseDuration,
		PlanningPageSize: accountSweepPlanningPageSize,
		NodeTimeout:      accountSweepNodeTimeout,
		BroadcastTimeout: accountSweepBroadcastTimeout,
	}
}

// Tasks returns the durable loops that make a Tron sweep lane run, one per
// stage so they progress and fail independently; the expiry loop is included
// because Tron can prove a no-send.
func (w *TronSweepWorker) Tasks(config TronSweepTaskConfig) []tasks.Task {
	if w == nil {
		return nil
	}
	return sweepTasks("tron", w, accountLaneTasks(config.PollInterval))
}

// TaskNames is what this lane schedules, derived from Tasks rather than
// restated beside it -- see SweepWorker.TaskNames for why.
func (w *TronSweepWorker) TaskNames(config TronSweepTaskConfig) []string {
	return taskNames(w.Tasks(config))
}
