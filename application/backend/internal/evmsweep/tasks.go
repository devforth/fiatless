package evmsweep

import (
	"cmp"
	"context"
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
		tasks.Burst(tasks.Task{
			Name: "canonical-evm-sweep-unpreparable", Timeout: time.Minute,
			CycleDelay: &poll, Do: w.ReleaseUnpreparableSweeps,
		}, 0),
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

func (w *SweepWorker) ReleaseUnpreparableSweeps(ctx context.Context) error {
	if w == nil || ctx == nil || w.planning == nil || w.planning.db == nil {
		return ErrInvalidSweepWorker
	}
	parked, err := TerminaliseExhaustedPreparation(
		ctx, w.planning.db, w.owner, w.networkIDs,
	)
	return stepped(ctx, parked, err, ErrNoExhaustedPreparation)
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
	// Reservation and broadcast run at a third of it, inside a signed Solana or XRPL transaction's ~1 minute.
	accountSweepPollInterval = 30 * time.Second
)

// Zero, outside tests, polls every accountSweepPollInterval.
func accountLaneTasks(poll time.Duration) LaneTaskConfig {
	return LaneTaskConfig{
		LeaseDuration: accountSweepLeaseDuration, NodeTimeout: accountSweepNodeTimeout,
		BroadcastTimeout: accountSweepBroadcastTimeout, PollInterval: cmp.Or(poll, accountSweepPollInterval),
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
	// Database-only exits: each ends every leg it can at once.
	return append(scheduled, tasks.Burst(tasks.Task{
		// Apart from recovery: that asks "did a worker crash mid-send", this "can the bytes still land".
		Name: prefix + "expiry", Timeout: time.Minute,
		CycleDelay: &exits, Do: w.TerminaliseExpired,
	}, 0), tasks.Burst(tasks.Task{
		Name: prefix + "reconciliation", Timeout: time.Minute,
		CycleDelay: &exits, Do: w.AdoptLanded,
	}, 0), tasks.Burst(tasks.Task{
		Name: prefix + "unpreparable", Timeout: time.Minute,
		CycleDelay: &exits, Do: w.ReleaseUnpreparableSweeps,
	}, 0))
}

// The share of its tick a node-reading lane may spend in runs back to back, so of the node's rate it may take.
const burstShareOfTick = 4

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
		tasks.Burst(tasks.Task{
			Name: prefix + "reserve", Timeout: reserveTimeout,
			CycleDelay: &reserve, Do: w.ReserveNext,
		}, fast/burstShareOfTick),
		tasks.Burst(tasks.Task{
			Name: prefix + "broadcast", Timeout: broadcastTimeout,
			CycleDelay: &broadcast, Do: w.ProcessNext,
		}, fast/burstShareOfTick),
		// Database-only: settles until none is left.
		tasks.Burst(tasks.Task{
			Name: prefix + "settlement", Timeout: time.Minute,
			CycleDelay: &settlement, Do: w.SettleNext,
		}, 0),
		{
			Name: prefix + "recovery", Timeout: time.Minute,
			CycleDelay: &recovery, Do: w.RecoverExpired,
		},
	}
}
