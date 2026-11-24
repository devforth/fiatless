package evmsweep

import (
	"cmp"
	"context"
	"sync"
	"sync/atomic"
	"time"

	"fiatless/internal/tasks"
	"fiatless/pkg/httpclient"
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
		burst(tasks.Task{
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
	return append(scheduled, burst(tasks.Task{
		// Apart from recovery: that asks "did a worker crash mid-send", this "can the bytes still land".
		Name: prefix + "expiry", Timeout: time.Minute,
		CycleDelay: &exits, Do: w.TerminaliseExpired,
	}, 0), burst(tasks.Task{
		Name: prefix + "reconciliation", Timeout: time.Minute,
		CycleDelay: &exits, Do: w.AdoptLanded,
	}, 0), burst(tasks.Task{
		Name: prefix + "unpreparable", Timeout: time.Minute,
		CycleDelay: &exits, Do: w.ReleaseUnpreparableSweeps,
	}, 0))
}

// The share of its tick a node-reading lane may spend in runs back to back, so of the node's rate it may take.
const burstShareOfTick = 4

type movedKey struct{}

// A burst's memo of the networks whose node answered as itself; a failed run ends the burst, so the next asks again.
type burstKey struct{}

// A step marks its run's context when it moved an item out of its stage, so the lane runs again at once.
func markMoved(ctx context.Context) {
	if moved, ok := ctx.Value(movedKey{}).(*atomic.Bool); ok {
		moved.Store(true)
	}
}

// The bursts' clock; a test sets its own, so a burst's length is not the host's load.
var burstNow = time.Now

// One item a run: a run that moved one runs again at once while the burst is younger than budget (0: no limit).
func burst(task tasks.Task, budget time.Duration) tasks.Task {
	var moved atomic.Bool
	var began atomic.Int64
	var identified atomic.Pointer[sync.Map]
	step := task.Do
	task.Do = func(ctx context.Context) error {
		if began.CompareAndSwap(0, burstNow().UnixNano()) {
			identified.Store(new(sync.Map))
		}
		moved.Store(false)
		succeeded := false
		// A failed or panicking run ends the burst whatever it marked; the runner recovers a panic and asks Again.
		defer func() {
			if !succeeded {
				moved.Store(false)
			}
		}()
		// Background: the scanner's requests take the node's limiter ahead of a burst's.
		run := context.WithValue(httpclient.WithBackgroundPriority(ctx), movedKey{}, &moved)
		err := step(context.WithValue(run, burstKey{}, identified.Load()))
		succeeded = err == nil
		return err
	}
	task.Again = func() bool {
		if moved.Load() && (budget <= 0 || burstNow().Sub(time.Unix(0, began.Load())) < budget) {
			return true
		}
		began.Store(0)
		return false
	}
	// Asked after a failed run too, only to end the burst there.
	task.AgainAfterFailure = true
	return task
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
		burst(tasks.Task{
			Name: prefix + "reserve", Timeout: reserveTimeout,
			CycleDelay: &reserve, Do: w.ReserveNext,
		}, fast/burstShareOfTick),
		burst(tasks.Task{
			Name: prefix + "broadcast", Timeout: broadcastTimeout,
			CycleDelay: &broadcast, Do: w.ProcessNext,
		}, fast/burstShareOfTick),
		// Database-only: settles until none is left.
		burst(tasks.Task{
			Name: prefix + "settlement", Timeout: time.Minute,
			CycleDelay: &settlement, Do: w.SettleNext,
		}, 0),
		{
			Name: prefix + "recovery", Timeout: time.Minute,
			CycleDelay: &recovery, Do: w.RecoverExpired,
		},
	}
}
