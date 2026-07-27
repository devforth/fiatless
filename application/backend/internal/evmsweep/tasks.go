package evmsweep

import (
	"time"

	"fiatless/internal/tasks"
)

// SweepTaskConfig bounds the seven recurring EVM sweep loops.
//
// It carries the deployment-owned values only. The node and broadcast budgets
// are DERIVED from the lease rather than configured, because every one of them
// has to satisfy an inequality NewSweepWorker enforces (each must finish inside
// the lease with the persistence margin to spare, and a broadcast must not
// outlast the scanner's reorg fence). Exposing them separately would let a
// deployment set a combination that refuses to start, and the refusal would name
// none of the four values involved.
type SweepTaskConfig struct {
	Owner            string
	LeaseDuration    time.Duration
	PlanningPageSize int
	// PollInterval paces the loops that only read the database. The two that
	// touch a node run on their own faster cadences below.
	PollInterval time.Duration
}

// evmSweepNodeBudgetDivisor splits the lease between the two node round trips a
// single tick can make and still leaves the persistence margin. At the 2m
// default lease this is 15s per call, which is generous for one JSON-RPC hop.
const evmSweepNodeBudgetDivisor = 8

// WorkerConfig projects the task config onto the worker's own bounds, so the two
// cannot drift apart at the call site.
func (config SweepTaskConfig) WorkerConfig() SweepWorkerConfig {
	budget := config.LeaseDuration / evmSweepNodeBudgetDivisor
	return SweepWorkerConfig{
		Owner:              config.Owner,
		LeaseDuration:      config.LeaseDuration,
		ObservationTimeout: budget,
		BroadcastTimeout:   budget,
		RetryDelay:         config.PollInterval,
		PlanningPageSize:   config.PlanningPageSize,
	}
}

// Tasks returns the durable loops that make an EVM sweep lane run.
//
// Seven names, one per stage, rather than one loop calling seven functions in
// order. The stages progress at different rates and fail independently: a node
// that is slow to answer a balance read must not stop settlement from closing
// legs whose transactions already confirmed, and a wedged reservation must not
// stop recovery from releasing a crashed broadcast.
func (w *SweepWorker) Tasks(config SweepTaskConfig) []tasks.Task {
	if w == nil {
		return nil
	}
	poll := config.PollInterval
	// The node-touching loops run faster than the database-only ones: a reserved
	// item is holding a fee against a freshness window, and a signed transaction
	// is holding a nonce.
	fast := config.PollInterval / 3
	if fast <= 0 {
		fast = config.PollInterval
	}
	// Each node-touching task is allowed to outlive its own lease plus the call
	// it makes; otherwise a slow node reads as a hung task and the supervisor
	// restarts work that was progressing.
	worker := config.WorkerConfig()
	broadcastTimeout := config.LeaseDuration + worker.BroadcastTimeout + 10*time.Second
	reserveTimeout := config.LeaseDuration + 2*worker.ObservationTimeout

	return []tasks.Task{
		{
			Name: "canonical-evm-sweep-session", Timeout: time.Minute,
			CycleDelay: &poll, Do: w.QueueSessions,
		},
		{
			Name: "canonical-evm-sweep-planning", Timeout: 2 * time.Minute,
			CycleDelay: &poll, Do: w.PlanNext,
		},
		{
			Name: "canonical-evm-sweep-reserve", Timeout: reserveTimeout,
			CycleDelay: &fast, Do: w.ReserveNext,
		},
		{
			Name: "canonical-evm-sweep-broadcast", Timeout: broadcastTimeout,
			CycleDelay: &fast, Do: w.ProcessNext,
		},
		{
			Name: "canonical-evm-sweep-settlement", Timeout: time.Minute,
			CycleDelay: &poll, Do: w.SettleNext,
		},
		{
			Name: "canonical-evm-sweep-recovery", Timeout: time.Minute,
			CycleDelay: &poll, Do: w.RecoverExpired,
		},
		{
			Name: "canonical-evm-sweep-reconciliation", Timeout: broadcastTimeout,
			CycleDelay: &poll, Do: w.ReconcileNext,
		},
	}
}

// SweepTaskNames lists every task Tasks emits, in order. ValidateTasks uses it so
// the expected set is stated once rather than restated at the call site, where a
// name could drift and a missing loop would go unnoticed.
func SweepTaskNames() []string {
	return []string{
		"canonical-evm-sweep-session",
		"canonical-evm-sweep-planning",
		"canonical-evm-sweep-reserve",
		"canonical-evm-sweep-broadcast",
		"canonical-evm-sweep-settlement",
		"canonical-evm-sweep-recovery",
		"canonical-evm-sweep-reconciliation",
	}
}
