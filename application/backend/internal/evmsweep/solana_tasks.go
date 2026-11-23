package evmsweep

import (
	"time"

	"fiatless/internal/tasks"
)

type SolanaSweepTaskConfig struct {
	// On when unset on testnet: config.ReadSettings; mainnet refuses the lane.
	Enabled bool `env:"SOLANA_SWEEP_ENABLED, default=false"`

	LamportsPerSignature int64 `env:"SOLANA_SWEEP_LAMPORTS_PER_SIGNATURE, default=5000"`

	// Reservation and broadcast run at a third of this: a signed tx expires after ~150 blocks (~1 min).
	PollInterval time.Duration `env:"SOLANA_SWEEP_POLL_INTERVAL, default=30s"`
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
