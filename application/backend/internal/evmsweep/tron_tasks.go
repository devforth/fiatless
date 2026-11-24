package evmsweep

import (
	"time"

	"fiatless/internal/tasks"
)

type TronSweepTaskConfig struct {
	// On when unset: config.ReadSettings.
	Enabled bool `env:"TRON_SWEEP_ENABLED, default=false"`
	// Tests only.
	PollInterval time.Duration
}

func (config TronSweepTaskConfig) WorkerConfig() TronSweepWorkerConfig {
	return TronSweepWorkerConfig{
		Owner:            "fiatless-tron-sweep",
		LeaseDuration:    accountSweepLeaseDuration,
		PlanningPageSize: accountSweepPlanningPageSize,
		NodeTimeout:      accountSweepNodeTimeout,
		BroadcastTimeout: accountSweepBroadcastTimeout,
	}
}

func (w *TronSweepWorker) Tasks(config TronSweepTaskConfig) []tasks.Task {
	if w == nil {
		return nil
	}
	return sweepTasks("tron", w, accountLaneTasks(config.PollInterval))
}

func (w *TronSweepWorker) TaskNames(config TronSweepTaskConfig) []string {
	return taskNames(w.Tasks(config))
}
