package evmsweep

import (
	"time"

	"fiatless/internal/tasks"
)

type XRPLSweepTaskConfig struct {
	// On when unset on testnet: config.ReadSettings; mainnet refuses the lane.
	Enabled bool `env:"XRPL_SWEEP_ENABLED, default=false"`

	// Above the 10-drop reference fee: the open-ledger cost escalates under load.
	FeeDrops int64 `env:"XRPL_SWEEP_FEE_DROPS, default=20"`

	// Reservation and broadcast run at a third of this: a signed consolidation expires in ~80 s.
	PollInterval time.Duration `env:"XRPL_SWEEP_POLL_INTERVAL, default=30s"`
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
