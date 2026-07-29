package evmsweep

import (
	"time"

	"fiatless/internal/tasks"
)

// XRPLSweepTaskConfig bounds the six recurring consolidation loops.
//
// Every interval is separately settable because the loops have genuinely
// different costs. Queueing and planning touch only the database. Reservation
// makes node round trips per item. Broadcast signs. Settlement and recovery are
// database-only again. Forcing them onto one cadence would either hammer the
// node or leave a wedged fee hold sitting for the slowest interval.
type XRPLSweepTaskConfig struct {
	// Enabled gates XRPL consolidation. Default off, like every money path.
	Enabled bool `env:"XRPL_SWEEP_ENABLED, default=false"`
	// Owner identifies this replica in every sweep lease it takes.
	Owner string `env:"XRPL_SWEEP_OWNER"`
	// LeaseDuration must outlive one claim-sign-broadcast cycle.
	LeaseDuration time.Duration `env:"XRPL_SWEEP_LEASE_DURATION, default=120s"`
	// PlanningPageSize bounds how many deposit accounts one planning tick enrols.
	PlanningPageSize int `env:"XRPL_SWEEP_PLANNING_PAGE_SIZE, default=250"`
	// NodeTimeout bounds a single observation or account-state round trip.
	NodeTimeout time.Duration `env:"XRPL_SWEEP_NODE_TIMEOUT, default=20s"`
	// BroadcastTimeout bounds the submit itself, inside the lease.
	//
	// It must stay SHORTER than NodeTimeout. BroadcastInitial sends inside the
	// database transaction that holds the sweep session row FOR UPDATE, and a
	// concurrent reservation for a different item of the same session waits on
	// that row inside its own NodeTimeout budget. A broadcast allowed to outlast
	// that budget starves reservations on an otherwise healthy lane.
	BroadcastTimeout time.Duration `env:"XRPL_SWEEP_BROADCAST_TIMEOUT, default=15s"`

	// FeeDrops is what a consolidation offers to burn.
	//
	// XRPL's reference fee is 10 drops and the open-ledger cost escalates under
	// load, so the default leaves headroom -- the same 20 the withdrawal lane
	// offers. It is settable rather than compiled in because it is a deployment
	// statement, and XRPLFeePolicyDigest hashes it: changing it makes plans
	// quoted before and after correctly non-comparable rather than silently
	// claiming one policy.
	FeeDrops int64 `env:"XRPL_SWEEP_FEE_DROPS, default=20"`

	// ObservationMaxAge is how stale a balance and reserve observation may be
	// when a plan commits against it.
	ObservationMaxAge time.Duration `env:"XRPL_SWEEP_OBSERVATION_MAX_AGE, default=2m"`
	// ReferenceMaxBlockGap is how far the chain may have moved past the ledger an
	// observation was taken at.
	//
	// It is counted in the canonical scanner's own POSITION, which on this chain
	// is a LEDGER INDEX and advances every four seconds or so. The default of 30
	// is about two minutes of wall clock, which matches the observation age above.
	ReferenceMaxBlockGap int64 `env:"XRPL_SWEEP_REFERENCE_MAX_BLOCK_GAP, default=30"`
	// ProviderQuoteMaxAge is how stale a fee quote may be at commit.
	ProviderQuoteMaxAge time.Duration `env:"XRPL_SWEEP_PROVIDER_QUOTE_MAX_AGE, default=15s"`

	SessionPollInterval  time.Duration `env:"XRPL_SWEEP_SESSION_POLL_INTERVAL, default=5m"`
	PlanningPollInterval time.Duration `env:"XRPL_SWEEP_PLANNING_POLL_INTERVAL, default=30s"`
	ReservePollInterval  time.Duration `env:"XRPL_SWEEP_RESERVE_POLL_INTERVAL, default=10s"`
	// BroadcastPollInterval is deliberately short. A signed consolidation is
	// accepted for twenty ledgers -- about eighty seconds -- and one that waits
	// for its submit burns most of that window in the queue.
	BroadcastPollInterval  time.Duration `env:"XRPL_SWEEP_BROADCAST_POLL_INTERVAL, default=5s"`
	SettlementPollInterval time.Duration `env:"XRPL_SWEEP_SETTLEMENT_POLL_INTERVAL, default=15s"`
	RecoveryPollInterval   time.Duration `env:"XRPL_SWEEP_RECOVERY_POLL_INTERVAL, default=15s"`
}

// WorkerConfig projects the task config onto the worker's own bounds, so the two
// cannot drift apart at the call site.
func (config XRPLSweepTaskConfig) WorkerConfig() XRPLSweepWorkerConfig {
	return XRPLSweepWorkerConfig{
		Owner:            config.Owner,
		LeaseDuration:    config.LeaseDuration,
		PlanningPageSize: config.PlanningPageSize,
		NodeTimeout:      config.NodeTimeout,
		BroadcastTimeout: config.BroadcastTimeout,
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
// There is no expiry loop here, and that absence is deliberate rather than
// forgotten -- see docs/V1-DEFINITION-OF-DONE.md. The Tron lane's
// `expired_unsent` exit is gated by protect_evm_sweep_leg_execution, whose
// no-send proof reads tron_sweep_transaction_intents BY NAME, so an XRPL leg
// cannot reach that terminal until that trigger learns this family's proof --
// last_ledger_sequence compared against the validated head this deployment has
// ingested, which migration 103's sidecar now records as an integer for exactly
// that purpose. Scheduling a loop that could only ever be refused would spin on
// rows it can never terminalise.
func (w *XRPLSweepWorker) Tasks(config XRPLSweepTaskConfig) []tasks.Task {
	if w == nil {
		return nil
	}
	session := config.SessionPollInterval
	planning := config.PlanningPollInterval
	reserve := config.ReservePollInterval
	broadcast := config.BroadcastPollInterval
	settlement := config.SettlementPollInterval
	recovery := config.RecoveryPollInterval

	// Each node-touching task is allowed to outlive its own lease plus the call
	// it makes; otherwise a slow node reads as a hung task and the supervisor
	// restarts work that was progressing.
	broadcastTimeout := config.LeaseDuration + config.BroadcastTimeout
	reserveTimeout := config.LeaseDuration + 2*config.NodeTimeout

	return []tasks.Task{
		{
			Name: "canonical-xrpl-sweep-session", Timeout: time.Minute,
			CycleDelay: &session, Do: w.QueueXRPLSweepSessions,
		},
		{
			Name: "canonical-xrpl-sweep-planning", Timeout: 2 * time.Minute,
			CycleDelay: &planning, Do: w.PlanNext,
		},
		{
			Name: "canonical-xrpl-sweep-reserve", Timeout: reserveTimeout,
			CycleDelay: &reserve, Do: w.ReserveNext,
		},
		{
			Name: "canonical-xrpl-sweep-broadcast", Timeout: broadcastTimeout,
			CycleDelay: &broadcast, Do: w.ProcessNext,
		},
		{
			Name: "canonical-xrpl-sweep-settlement", Timeout: time.Minute,
			CycleDelay: &settlement, Do: w.SettleNext,
		},
		{
			Name: "canonical-xrpl-sweep-recovery", Timeout: time.Minute,
			CycleDelay: &recovery, Do: w.RecoverExpired,
		},
	}
}

// TaskNames is what this lane actually schedules, DERIVED from Tasks rather than
// restated beside it.
//
// Derived on purpose. A hand-maintained list falls behind the lane it describes
// -- this project shipped a withdrawal lane whose settlement loop was missing
// from its own name list -- and the coverage check reading that list would then
// refuse every start with no clue why.
func (w *XRPLSweepWorker) TaskNames(config XRPLSweepTaskConfig) []string {
	scheduled := w.Tasks(config)
	names := make([]string, 0, len(scheduled))
	for _, task := range scheduled {
		names = append(names, task.Name)
	}
	return names
}
