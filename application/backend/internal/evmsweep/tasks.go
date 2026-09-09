package evmsweep

import (
	"context"
	"errors"
	"time"

	"fiatless/internal/tasks"
)

// SweepTaskConfig carries the deployment-owned bounds of the nine EVM sweep
// loops. The node and broadcast budgets are derived from the lease because each
// must satisfy an inequality NewSweepWorker enforces; configuring them
// separately would let a deployment refuse to start without naming why.
type SweepTaskConfig struct {
	Owner            string
	LeaseDuration    time.Duration
	PlanningPageSize int
	// PollInterval paces the loops that only read the database. The two that
	// touch a node run on their own faster cadences below.
	PollInterval time.Duration
}

// evmSweepNodeBudgetDivisor splits the lease between the two node round trips
// one tick can make, leaving the persistence margin: 15s per call at the 2m lease.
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

// Tasks returns the durable loops of an EVM sweep lane: the six every lane runs
// (sweepLoopTasks) plus node-polling reconciliation, reorg escalation and the
// unpreparable-leg exit. One task per stage, because stages progress at
// different rates and must fail independently.
func (w *SweepWorker) Tasks(config SweepTaskConfig) []tasks.Task {
	if w == nil {
		return nil
	}
	poll := config.PollInterval
	worker := config.WorkerConfig()
	// Ten seconds on top of the send budget: a slow hosted provider must read as
	// slow, not as a hung task the supervisor restarts mid-send.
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

// TaskNames is derived from Tasks rather than restated beside it, so the
// coverage check that reads it cannot fall behind the lane.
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

// staleReorgReappearanceWindow is how long an orphaned sweep transaction may
// stay missing before a human is asked to look: far beyond any supported reorg
// depth, far below the point a frozen project balance becomes an outage.
// ponytail: a constant, not a config knob; make it one when a deployment has a
// network whose reorgs outlast it.
const (
	staleReorgReappearanceWindow = 30 * time.Minute
	staleReorgParkBatch          = 25
)

// ParkStaleReorgs escalates the orphaned sweeps whose transaction never came
// back, on this worker's networks only. A safety property with no clock is not
// a safety property.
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
// its whole preparation budget and can never be claimed again. Left active, the
// hold understates the project's balance and keeps the address in
// active_evm_address_lanes forever. Nothing eligible is not an error.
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

// LaneTaskConfig is the slice of a chain's task config the shared loops need:
// the durations the two node-touching timeouts derive from, and the poll
// interval every loop paces itself from (tasks.Pace). It is not named
// WorkerConfig because that name is taken: this package has four
// WorkerConfig() methods, three of which now return WorkerConfig itself and
// EVM's the differently shaped SweepWorkerConfig.
type LaneTaskConfig struct {
	LeaseDuration    time.Duration
	NodeTimeout      time.Duration
	BroadcastTimeout time.Duration
	PollInterval     time.Duration
}

// The account-model lanes (Tron, Solana, XRPL) share one set of worker bounds.
// They are constants because each must satisfy an inequality
// newChainSweepWorker enforces, and a deployment could set one without the
// others.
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

// sweepLoops are the six loops every sweep lane runs.
type sweepLoops interface {
	QueueSessions(context.Context) error
	ReserveNext(context.Context) error
	PlanNext(context.Context) error
	ProcessNext(context.Context) error
	SettleNext(context.Context) error
	RecoverExpired(context.Context) error
}

// laneWorker is what sweepTasks needs from an account-model sweep worker: the
// six loops plus the expiry exit and whether the lane's family can prove one.
type laneWorker interface {
	sweepLoops
	TerminaliseExpired(context.Context) error
	provesExpiryUnsent() bool
}

// sweepTasks builds the loops every account-model sweep registers: six always,
// plus the expiry loop where the family's no-send proof is readable
// (chainLane.provesExpiryUnsent).
func sweepTasks(chain string, w laneWorker, cfg LaneTaskConfig) []tasks.Task {
	prefix := "canonical-" + chain + "-sweep-"
	scheduled := sweepLoopTasks(prefix, w, cfg)
	if !w.provesExpiryUnsent() {
		return scheduled
	}
	expiry, _ := tasks.Pace(cfg.PollInterval)
	return append(scheduled, tasks.Task{
		// Separate from recovery: recovery asks "did this worker crash
		// mid-send", expiry asks "can these bytes still be included at all".
		Name: prefix + "expiry", Timeout: time.Minute,
		CycleDelay: &expiry, Do: w.TerminaliseExpired,
	})
}

// sweepLoopTasks builds the six loops under one name prefix.
func sweepLoopTasks(prefix string, w sweepLoops, cfg LaneTaskConfig) []tasks.Task {
	slow, fast := tasks.Pace(cfg.PollInterval)
	session, planning, settlement, recovery := slow, slow, slow, slow
	reserve, broadcast := fast, fast

	// A node-touching task may outlive its lease plus the call it makes, or a
	// slow node reads as a hung task the supervisor restarts.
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
