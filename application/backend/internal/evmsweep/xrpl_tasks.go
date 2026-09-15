package evmsweep

import (
	"time"

	"fiatless/internal/tasks"
)

// XRPLSweepTaskConfig is the deployment-owned part of the consolidation lane:
// the switch, the offered fee and one cadence. The worker bounds are the
// shared account-model constants (accountLaneTasks).
type XRPLSweepTaskConfig struct {
	// Enabled gates XRPL consolidation. Default off, like every money path.
	Enabled bool `env:"XRPL_SWEEP_ENABLED, default=false"`

	// FeeDrops is what a consolidation offers to burn: the reference fee is 10
	// and the open-ledger cost escalates under load. XRPLFeePolicyDigest hashes
	// it, so a change makes earlier plans non-comparable.
	FeeDrops int64 `env:"XRPL_SWEEP_FEE_DROPS, default=20"`

	// PollInterval paces the read-only loops; reservation and broadcast run at
	// a third of it, because a signed consolidation is accepted for about
	// eighty seconds.
	PollInterval time.Duration `env:"XRPL_SWEEP_POLL_INTERVAL, default=30s"`
}

// WorkerConfig projects the shared bounds onto the worker's own, so the two
// cannot drift apart at the call site.
func (config XRPLSweepTaskConfig) WorkerConfig() XRPLSweepWorkerConfig {
	return XRPLSweepWorkerConfig{
		Owner:            "fiatless-xrpl-sweep",
		LeaseDuration:    accountSweepLeaseDuration,
		PlanningPageSize: accountSweepPlanningPageSize,
		NodeTimeout:      accountSweepNodeTimeout,
		BroadcastTimeout: accountSweepBroadcastTimeout,
	}
}

// Tasks returns the durable loops of an XRPL consolidation lane: one per
// stage, since the stages progress and fail independently, plus the exit that
// releases a leg rejected before its send (version 28); a refused send is
// ambiguous and still has no exit here, its last ledger sits in a sidecar the
// schema does not read.
func (w *XRPLSweepWorker) Tasks(config XRPLSweepTaskConfig) []tasks.Task {
	if w == nil {
		return nil
	}
	return sweepTasks("xrpl", w, accountLaneTasks(config.PollInterval))
}

// TaskNames is what this lane schedules, derived from Tasks so the list cannot
// fall behind the lane.
func (w *XRPLSweepWorker) TaskNames(config XRPLSweepTaskConfig) []string {
	return taskNames(w.Tasks(config))
}
