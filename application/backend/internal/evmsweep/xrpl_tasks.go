package evmsweep

import (
	"time"

	"fiatless/internal/tasks"
)

type XRPLSweepTaskConfig struct {
	// On when unset on testnet: config.ReadSettings; mainnet refuses the lane.
	Enabled bool `env:"XRPL_SWEEP_ENABLED, default=false"`
	// Tests only.
	PollInterval time.Duration
}

func (config XRPLSweepTaskConfig) WorkerConfig() XRPLSweepWorkerConfig {
	return XRPLSweepWorkerConfig{
		Owner:            "fiatless-xrpl-sweep",
		LeaseDuration:    accountSweepLeaseDuration,
		PlanningPageSize: accountSweepPlanningPageSize,
		NodeTimeout:      accountSweepNodeTimeout,
		BroadcastTimeout: accountSweepBroadcastTimeout,
	}
}

func (w *XRPLSweepWorker) Tasks(config XRPLSweepTaskConfig) []tasks.Task {
	if w == nil {
		return nil
	}
	return sweepTasks("xrpl", w, accountLaneTasks(config.PollInterval))
}

func (w *XRPLSweepWorker) TaskNames(config XRPLSweepTaskConfig) []string {
	return taskNames(w.Tasks(config))
}
