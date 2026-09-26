package evmsweep

import (
	"context"
	"errors"
	"time"

	"fiatless/internal/tasks"
)

// Node and broadcast budgets derive from the lease: NewSweepWorker enforces inequalities between them.
type SweepTaskConfig struct {
	Owner            string
	LeaseDuration    time.Duration
	PlanningPageSize int
	PollInterval     time.Duration
}

// Leaves room for two node round trips per tick plus the persistence margin inside one lease.
const evmSweepNodeBudgetDivisor = 8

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

func (w *SweepWorker) Tasks(config SweepTaskConfig) []tasks.Task {
	if w == nil {
		return nil
	}
	poll := config.PollInterval
	worker := config.WorkerConfig()
	// Headroom over the send budget: a slow provider must not look hung and be restarted mid-send.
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

// Far beyond any supported reorg depth; make it configurable if a network's reorgs can outlast it.
const (
	staleReorgReappearanceWindow = 30 * time.Minute
	staleReorgParkBatch          = 25
)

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

type LaneTaskConfig struct {
	LeaseDuration    time.Duration
	NodeTimeout      time.Duration
	BroadcastTimeout time.Duration
	PollInterval     time.Duration
}

// Constants, not config: newChainSweepWorker enforces inequalities between them.
const (
	accountSweepLeaseDuration    = 120 * time.Second
	accountSweepPlanningPageSize = 250
	accountSweepNodeTimeout      = 20 * time.Second
	accountSweepBroadcastTimeout = 15 * time.Second
)

func accountLaneTasks(poll time.Duration) LaneTaskConfig {
	return LaneTaskConfig{
		LeaseDuration: accountSweepLeaseDuration, NodeTimeout: accountSweepNodeTimeout,
		BroadcastTimeout: accountSweepBroadcastTimeout, PollInterval: poll,
	}
}

type sweepLoops interface {
	QueueSessions(context.Context) error
	ReserveNext(context.Context) error
	PlanNext(context.Context) error
	ProcessNext(context.Context) error
	SettleNext(context.Context) error
	RecoverExpired(context.Context) error
}

type laneWorker interface {
	sweepLoops
	TerminaliseExpired(context.Context) error
	AdoptLanded(context.Context) error
	ReleaseUnpreparableSweeps(context.Context) error
}

func sweepTasks(chain string, w laneWorker, cfg LaneTaskConfig) []tasks.Task {
	prefix := "canonical-" + chain + "-sweep-"
	scheduled := sweepLoopTasks(prefix, w, cfg)
	exits, _ := tasks.Pace(cfg.PollInterval)
	return append(scheduled, tasks.Task{
		// Apart from recovery: that asks "did a worker crash mid-send", this "can the bytes still land".
		Name: prefix + "expiry", Timeout: time.Minute,
		CycleDelay: &exits, Do: w.TerminaliseExpired,
	}, tasks.Task{
		Name: prefix + "reconciliation", Timeout: time.Minute,
		CycleDelay: &exits, Do: w.AdoptLanded,
	}, tasks.Task{
		Name: prefix + "unpreparable", Timeout: time.Minute,
		CycleDelay: &exits, Do: w.ReleaseUnpreparableSweeps,
	})
}

func sweepLoopTasks(prefix string, w sweepLoops, cfg LaneTaskConfig) []tasks.Task {
	slow, fast := tasks.Pace(cfg.PollInterval)
	session, planning, settlement, recovery := slow, slow, slow, slow
	reserve, broadcast := fast, fast

	// Lease plus node budget, or a slow node reads as a hung task the supervisor restarts.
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
