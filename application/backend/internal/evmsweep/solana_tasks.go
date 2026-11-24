package evmsweep

import (
	"time"

	"fiatless/internal/tasks"
)

type SolanaSweepTaskConfig struct {
	// On when unset on testnet: config.ReadSettings; mainnet refuses the lane.
	Enabled bool `env:"SOLANA_SWEEP_ENABLED, default=false"`
	// Tests only.
	PollInterval time.Duration
}

func (config SolanaSweepTaskConfig) WorkerConfig() SolanaSweepWorkerConfig {
	return SolanaSweepWorkerConfig{
		Owner:            "fiatless-solana-sweep",
		LeaseDuration:    accountSweepLeaseDuration,
		PlanningPageSize: accountSweepPlanningPageSize,
		NodeTimeout:      accountSweepNodeTimeout,
		BroadcastTimeout: accountSweepBroadcastTimeout,
	}
}

func (w *SolanaSweepWorker) Tasks(config SolanaSweepTaskConfig) []tasks.Task {
	if w == nil {
		return nil
	}
	return sweepTasks("solana", w, accountLaneTasks(config.PollInterval))
}

func (w *SolanaSweepWorker) TaskNames(config SolanaSweepTaskConfig) []string {
	return taskNames(w.Tasks(config))
}
