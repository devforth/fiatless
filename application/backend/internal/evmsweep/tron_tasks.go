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
	// PollInterval paces the loops that only read the database, including the
	// expiry loop that returns a wedged fee hold to the project; reservation
	// and broadcast run at a third of it.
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

// Tasks returns the durable loops that make a Tron sweep lane run.
//
// Seven names, one per stage, rather than one loop calling seven functions in
// order. The stages progress at different rates and fail independently: a node
// that is slow to answer a balance read must not stop settlement from closing
// legs whose transactions already confirmed, and a wedged reservation must not
// stop the expiry loop from releasing fee holds. A single loop would couple all
// of that to its slowest step.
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
