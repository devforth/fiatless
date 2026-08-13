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

// Tasks returns the durable loops that make an EVM sweep lane run.
//
// Eight names, one per stage, rather than one loop calling eight functions in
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
		{
			Name: "canonical-evm-sweep-reorg-escalation", Timeout: time.Minute,
			CycleDelay: &poll, Do: w.ParkStaleReorgs,
		},
		{
			Name: "canonical-evm-sweep-unpreparable", Timeout: time.Minute,
			CycleDelay: &poll, Do: w.ReleaseUnpreparableSweeps,
		},
	}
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
		"canonical-evm-sweep-reorg-escalation",
		"canonical-evm-sweep-unpreparable",
	}
}

// LaneTaskConfig is the slice of a chain's task config that sweepTasks needs:
// one poll interval per stage, plus the three durations LeaseDuration,
// NodeTimeout and BroadcastTimeout derive the two node-touching timeouts
// from. TronSweepTaskConfig, SolanaSweepTaskConfig and XRPLSweepTaskConfig
// each project their own fields onto it at the call site, the same way they
// already project onto their own per-chain SweepWorkerConfig.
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

	SessionInterval   time.Duration
	PlanInterval      time.Duration
	ReserveInterval   time.Duration
	BroadcastInterval time.Duration
	SettleInterval    time.Duration
	RecoveryInterval  time.Duration
}

// laneWorker is the six-method handle sweepTasks needs from an account-model
// sweep worker. Every method but QueueSessions is already named identically
// across *TronSweepWorker, *SolanaSweepWorker and *XRPLSweepWorker; each call
// site adapts its own QueueSessions because a Go method name, unlike the task
// name strings below, cannot be composed with the chain segment.
//
// Task 8's chainSweepWorker implements this same interface, so the two
// collapses share it rather than each declaring their own.
type laneWorker interface {
	QueueSessions(context.Context) error
	ReserveNext(context.Context) error
	PlanNext(context.Context) error
	ProcessNext(context.Context) error
	SettleNext(context.Context) error
	RecoverExpired(context.Context) error
}

// sweepTasks builds the six lane loops every account-model sweep registers.
// The three per-chain builders it replaces differed only in the chain segment
// of each name; Tron's expiry loop is appended by its caller because only Tron
// has a trigger-backed proof that no send occurred.
func sweepTasks(chain string, w laneWorker, cfg LaneTaskConfig) []tasks.Task {
	prefix := "canonical-" + chain + "-sweep-"
	session := cfg.SessionInterval
	planning := cfg.PlanInterval
	reserve := cfg.ReserveInterval
	broadcast := cfg.BroadcastInterval
	settlement := cfg.SettleInterval
	recovery := cfg.RecoveryInterval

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
