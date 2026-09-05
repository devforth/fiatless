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

	// FeeDrops is what a consolidation offers to burn.
	//
	// XRPL's reference fee is 10 drops and the open-ledger cost escalates under
	// load, so the default leaves headroom -- the same 20 the withdrawal lane
	// offers. It is settable rather than compiled in because it is a deployment
	// statement, and XRPLFeePolicyDigest hashes it: changing it makes plans
	// quoted before and after correctly non-comparable rather than silently
	// claiming one policy.
	FeeDrops int64 `env:"XRPL_SWEEP_FEE_DROPS, default=20"`

	// PollInterval paces the loops that only read the database; reservation
	// and broadcast run at a third of it, because a signed consolidation is
	// accepted for twenty ledgers -- about eighty seconds -- and one that waits
	// for its submit burns most of that window in the queue.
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

// Tasks returns the durable loops that make an XRPL consolidation lane run.
//
// Six names, one per stage, rather than one loop calling six functions in order.
// The stages progress at different rates and fail independently: a node slow to
// answer a balance read must not stop settlement from closing legs whose
// transactions already validated, and a wedged reservation must not stop
// recovery from routing a crashed send.
//
// There is no expiry loop here: see XRPLSweepWorker.provesExpiryUnsent.
func (w *XRPLSweepWorker) Tasks(config XRPLSweepTaskConfig) []tasks.Task {
	if w == nil {
		return nil
	}
	return sweepTasks("xrpl", w, accountLaneTasks(config.PollInterval))
}

// TaskNames is what this lane actually schedules, DERIVED from Tasks rather than
// restated beside it.
//
// Derived on purpose. A hand-maintained list falls behind the lane it describes
// -- this project shipped a withdrawal lane whose settlement loop was missing
// from its own name list -- and the coverage check reading that list would then
// refuse every start with no clue why.
func (w *XRPLSweepWorker) TaskNames(config XRPLSweepTaskConfig) []string {
	return taskNames(w.Tasks(config))
}
