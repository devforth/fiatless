package evmsweep

import (
	"time"

	"fiatless/internal/tasks"
)

// SolanaSweepTaskConfig is the deployment-owned part of the consolidation
// lane: the switch, the base fee and one cadence. The worker bounds are the
// shared account-model constants (accountLaneTasks).
type SolanaSweepTaskConfig struct {
	// Enabled gates Solana consolidation. Default off, like every money path.
	Enabled bool `env:"SOLANA_SWEEP_ENABLED, default=false"`

	// LamportsPerSignature is the cluster's base fee, paid twice per
	// consolidation. It is a governance parameter, and SolanaFeePolicyDigest
	// hashes it, so a change makes earlier plans non-comparable.
	LamportsPerSignature int64 `env:"SOLANA_SWEEP_LAMPORTS_PER_SIGNATURE, default=5000"`

	// PollInterval paces the database-only loops; reservation and broadcast run
	// at a third of it, because a signed consolidation is accepted for roughly
	// 150 blocks, about a minute.
	PollInterval time.Duration `env:"SOLANA_SWEEP_POLL_INTERVAL, default=30s"`
}

// WorkerConfig projects the shared bounds onto the worker's own, so the two
// cannot drift apart at the call site.
func (config SolanaSweepTaskConfig) WorkerConfig() SolanaSweepWorkerConfig {
	return SolanaSweepWorkerConfig{
		Owner:            "fiatless-solana-sweep",
		LeaseDuration:    accountSweepLeaseDuration,
		PlanningPageSize: accountSweepPlanningPageSize,
		NodeTimeout:      accountSweepNodeTimeout,
		BroadcastTimeout: accountSweepBroadcastTimeout,
	}
}

// Tasks returns the durable loops that make a Solana consolidation lane run,
// one per stage so they progress and fail independently, plus the exit that
// releases a leg rejected before its send (version 28); a send the cluster
// refused is ambiguous and still has no exit here, its blockhash horizon sits
// in a sidecar the schema does not read.
func (w *SolanaSweepWorker) Tasks(config SolanaSweepTaskConfig) []tasks.Task {
	if w == nil {
		return nil
	}
	return sweepTasks("solana", w, accountLaneTasks(config.PollInterval))
}

// TaskNames is what this lane schedules, derived from Tasks so the list cannot
// fall behind the lane it describes.
func (w *SolanaSweepWorker) TaskNames(config SolanaSweepTaskConfig) []string {
	return taskNames(w.Tasks(config))
}
