package evmsweep

import (
	"context"
	"errors"
	"time"

	"fiatless/internal/tasks"
)

// SweepTaskConfig bounds the eight recurring EVM sweep loops.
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

// Tasks returns the durable loops that make an EVM sweep lane run: the six
// every sweep lane runs (sweepLoopTasks) plus the three only EVM needs --
// node-polling reconciliation, reorg escalation and the unpreparable-leg exit.
//
// Nine names, one per stage, rather than one loop calling nine functions in
// order. The stages progress at different rates and fail independently: a node
// that is slow to answer a balance read must not stop settlement from closing
// legs whose transactions already confirmed, and a wedged reservation must not
// stop recovery from releasing a crashed broadcast.
func (w *SweepWorker) Tasks(config SweepTaskConfig) []tasks.Task {
	if w == nil {
		return nil
	}
	poll := config.PollInterval
	worker := config.WorkerConfig()
	// Ten seconds on top of the send budget: an EVM send is one JSON-RPC hop
	// that hosted providers occasionally stall on, and a slow node must read as
	// slow rather than as a hung task the supervisor restarts mid-send.
	broadcastTimeout := worker.BroadcastTimeout + 10*time.Second
	scheduled := sweepLoopTasks("canonical-evm-sweep-", w, LaneTaskConfig{
		LeaseDuration: config.LeaseDuration, NodeTimeout: worker.ObservationTimeout,
		BroadcastTimeout: broadcastTimeout, PollInterval: poll,
	})
	return append(scheduled,
		tasks.Task{
			Name:       "canonical-evm-sweep-reconciliation",
			Timeout:    config.LeaseDuration + broadcastTimeout,
			CycleDelay: &poll, Do: w.ReconcileNext,
		},
		tasks.Task{
			Name: "canonical-evm-sweep-reorg-escalation", Timeout: time.Minute,
			CycleDelay: &poll, Do: w.ParkStaleReorgs,
		},
		tasks.Task{
			Name: "canonical-evm-sweep-unpreparable", Timeout: time.Minute,
			CycleDelay: &poll, Do: w.ReleaseUnpreparableSweeps,
		},
	)
}

// TaskNames is what this lane schedules, derived from Tasks rather than
// restated beside it. A hand-maintained list falls behind the lane it
// describes -- this project shipped a withdrawal lane whose settlement loop was
// missing from its own name list -- and the coverage check reading that list
// would then refuse every start with no clue why.
func (w *SweepWorker) TaskNames(config SweepTaskConfig) []string {
	return taskNames(w.Tasks(config))
}

func taskNames(scheduled []tasks.Task) []string {
	names := make([]string, 0, len(scheduled))
	for _, task := range scheduled {
		names = append(names, task.Name)
	}
	return names
}

// staleReorgReappearanceWindow is how long an orphaned sweep transaction is
// given to come back before a human is asked to look.
//
// Freezing the swept accounts is correct while the transaction's fate is
// unknown; leaving them frozen forever with nothing raised is not. Thirty
// minutes is far beyond any reorg depth a supported network produces and far
// below the point at which a frozen project balance becomes an outage.
//
// ponytail: a constant, not a config knob. Make it one when a deployment
// actually has a network whose reorgs outlast it.
const (
	staleReorgReappearanceWindow = 30 * time.Minute
	staleReorgParkBatch          = 25
)

// ParkStaleReorgs escalates the orphaned sweeps whose transaction never came
// back, on this worker's networks only.
//
// It exists as a task because ParkStaleReorgCases had no scheduled caller at
// all: every reorg case that failed to reappear sat 'open' forever with the
// swept accounts frozen behind it, and the only thing that noticed was a manual
// query. A safety property with no clock is not a safety property.
func (w *SweepWorker) ParkStaleReorgs(ctx context.Context) error {
	if w == nil || ctx == nil || w.planning == nil {
		return ErrInvalidSweepWorker
	}
	_, err := ParkStaleReorgCases(
		ctx, w.planning.db, w.owner, w.networkIDs,
		staleReorgReappearanceWindow, staleReorgParkBatch,
	)
	return err
}

// ReleaseUnpreparableSweeps gives back the fee hold of one sweep leg that spent
// its whole preparation budget and can never be claimed again.
//
// It exists as a task for the reason ParkStaleReorgs does. Before migration 112 an
// EVM sweep fee hold had NO failure exit — it left 'active' only by succeeding —
// so a leg that could never be prepared held it forever, understating the
// customer's available balance, consuming outbound solvency headroom, and keeping
// the address in active_evm_address_lanes so no asset at that address could ever
// be swept again. A safety property with no clock is not a safety property, and an
// exit with no scheduled caller is not an exit.
//
// Nothing eligible is the ordinary answer and is not an error.
func (w *SweepWorker) ReleaseUnpreparableSweeps(ctx context.Context) error {
	if w == nil || ctx == nil || w.planning == nil || w.planning.db == nil {
		return ErrInvalidSweepWorker
	}
	_, err := TerminaliseExhaustedPreparation(
		ctx, w.planning.db, w.owner, w.networkIDs,
	)
	if errors.Is(err, ErrNoExhaustedPreparation) {
		return nil
	}
	return err
}

// LaneTaskConfig is the slice of a chain's task config that sweepTasks needs:
// the three durations the two node-touching timeouts derive from, and the one
// poll interval every loop paces itself from (tasks.Pace): the loops that only
// read the database run at it, and the two that hold a fee reservation or a
// signed transaction against a freshness window run at a third of it.
//
// Named LaneTaskConfig, not WorkerConfig, because this package already has
// four WorkerConfig() *methods* (on SweepTaskConfig and its three per-chain
// counterparts) returning four different chain-specific types; a same-named
// package-level type sitting beside them reads as one more of those methods'
// return values until it isn't.
type LaneTaskConfig struct {
	LeaseDuration    time.Duration
	NodeTimeout      time.Duration
	BroadcastTimeout time.Duration
	PollInterval     time.Duration
}

// The account-model lanes (Tron, Solana, XRPL) share one set of worker
// bounds. They are constants rather than knobs because each has to satisfy an
// inequality newChainSweepWorker enforces -- every node call fits inside the
// lease with the persistence margin to spare, and the broadcast fits inside
// the node budget because it holds the session row a concurrent reservation
// waits on -- and a deployment could set one without the others.
const (
	accountSweepLeaseDuration    = 120 * time.Second
	accountSweepPlanningPageSize = 250
	accountSweepNodeTimeout      = 20 * time.Second
	accountSweepBroadcastTimeout = 15 * time.Second
)

// accountLaneTasks projects the shared bounds and one lane's poll interval
// onto what sweepTasks needs.
func accountLaneTasks(poll time.Duration) LaneTaskConfig {
	return LaneTaskConfig{
		LeaseDuration: accountSweepLeaseDuration, NodeTimeout: accountSweepNodeTimeout,
		BroadcastTimeout: accountSweepBroadcastTimeout, PollInterval: poll,
	}
}

// sweepLoops are the six loops every sweep lane runs. *SweepWorker (EVM) and
// the account-model workers all have them.
type sweepLoops interface {
	QueueSessions(context.Context) error
	ReserveNext(context.Context) error
	PlanNext(context.Context) error
	ProcessNext(context.Context) error
	SettleNext(context.Context) error
	RecoverExpired(context.Context) error
}

// laneWorker is the handle sweepTasks needs from an account-model sweep
// worker: the six loops from the embedded chainSweepWorker, plus the expiry
// exit and whether the lane's family can prove one.
type laneWorker interface {
	sweepLoops
	TerminaliseExpired(context.Context) error
	provesExpiryUnsent() bool
}

// sweepTasks builds the lane loops every account-model sweep registers: six
// always, plus the expiry loop on a family whose no-send proof the schema can
// read (see chainLane.provesExpiryUnsent).
func sweepTasks(chain string, w laneWorker, cfg LaneTaskConfig) []tasks.Task {
	prefix := "canonical-" + chain + "-sweep-"
	scheduled := sweepLoopTasks(prefix, w, cfg)
	if !w.provesExpiryUnsent() {
		return scheduled
	}
	expiry, _ := tasks.Pace(cfg.PollInterval)
	return append(scheduled, tasks.Task{
		// The task that returns a wedged fee hold to the project. It is
		// separate from recovery because the two answer different questions:
		// recovery asks "did this worker crash mid-send", expiry asks "can
		// these bytes still be included at all".
		Name: prefix + "expiry", Timeout: time.Minute,
		CycleDelay: &expiry, Do: w.TerminaliseExpired,
	})
}

// sweepLoopTasks builds the six loops under one name prefix.
func sweepLoopTasks(prefix string, w sweepLoops, cfg LaneTaskConfig) []tasks.Task {
	slow, fast := tasks.Pace(cfg.PollInterval)
	session, planning, settlement, recovery := slow, slow, slow, slow
	reserve, broadcast := fast, fast

	// Each node-touching task is allowed to outlive its own lease plus the call
	// it makes; otherwise a slow node reads as a hung task and the supervisor
	// restarts work that was progressing.
	broadcastTimeout := cfg.LeaseDuration + cfg.BroadcastTimeout
	reserveTimeout := cfg.LeaseDuration + 2*cfg.NodeTimeout

	return []tasks.Task{
		{
			Name: prefix + "session", Timeout: time.Minute,
			CycleDelay: &session, Do: w.QueueSessions,
		},
		{
			Name: prefix + "planning", Timeout: 2 * time.Minute,
			CycleDelay: &planning, Do: w.PlanNext,
		},
		{
			Name: prefix + "reserve", Timeout: reserveTimeout,
			CycleDelay: &reserve, Do: w.ReserveNext,
		},
		{
			Name: prefix + "broadcast", Timeout: broadcastTimeout,
			CycleDelay: &broadcast, Do: w.ProcessNext,
		},
		{
			Name: prefix + "settlement", Timeout: time.Minute,
			CycleDelay: &settlement, Do: w.SettleNext,
		},
		{
			Name: prefix + "recovery", Timeout: time.Minute,
			CycleDelay: &recovery, Do: w.RecoverExpired,
		},
	}
}
