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

	// LamportsPerSignature is the cluster's base fee, and a consolidation pays it
	// TWICE — once for the treasury as fee payer and once for the deposit wallet
	// as authority.
	//
	// It is settable rather than compiled in because it is a cluster governance
	// parameter, and SolanaFeePolicyDigest hashes it: changing it makes plans
	// quoted before and after correctly non-comparable rather than silently
	// claiming one policy.
	LamportsPerSignature int64 `env:"SOLANA_SWEEP_LAMPORTS_PER_SIGNATURE, default=5000"`

	// PollInterval paces the loops that only read the database; reservation
	// and broadcast run at a third of it, because a signed consolidation is
	// accepted for roughly 150 blocks — about a minute — and one that waits for
	// its send burns most of that window in the queue.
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

// Tasks returns the durable loops that make a Solana consolidation lane run.
//
// Six names, one per stage, rather than one loop calling six functions in order.
// The stages progress at different rates and fail independently: a cluster slow
// to answer a balance read must not stop settlement from closing legs whose
// transactions already confirmed, and a wedged reservation must not stop
// recovery from routing a crashed send.
//
// There is no expiry loop here: see SolanaSweepWorker.provesExpiryUnsent.
func (w *SolanaSweepWorker) Tasks(config SolanaSweepTaskConfig) []tasks.Task {
	if w == nil {
		return nil
	}
	return sweepTasks("solana", w, accountLaneTasks(config.PollInterval))
}

// TaskNames is what this lane actually schedules, DERIVED from Tasks rather than
// restated beside it.
//
// Derived on purpose. A hand-maintained list falls behind the lane it describes
// — this project shipped a withdrawal lane whose settlement loop was missing
// from its own name list — and the coverage check reading that list would then
// refuse every start with no clue why.
func (w *SolanaSweepWorker) TaskNames(config SolanaSweepTaskConfig) []string {
	return taskNames(w.Tasks(config))
}
