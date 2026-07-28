package evmsweep

import (
	"time"

	"fiatless/internal/tasks"
)

// SolanaSweepTaskConfig bounds the six recurring consolidation loops.
//
// Every interval is separately settable because the loops have genuinely
// different costs. Queueing and planning touch only the database. Reservation
// makes node round trips per item. Broadcast signs. Settlement and recovery are
// database-only again. Forcing them onto one cadence would either hammer the
// cluster or leave a wedged fee hold sitting for the slowest interval.
type SolanaSweepTaskConfig struct {
	// Enabled gates Solana consolidation. Default off, like every money path.
	Enabled bool `env:"SOLANA_SWEEP_ENABLED, default=false"`
	// Owner identifies this replica in every sweep lease it takes.
	Owner string `env:"SOLANA_SWEEP_OWNER"`
	// LeaseDuration must outlive one claim-sign-broadcast cycle.
	LeaseDuration time.Duration `env:"SOLANA_SWEEP_LEASE_DURATION, default=120s"`
	// PlanningPageSize bounds how many deposit wallets one planning tick enrols.
	PlanningPageSize int `env:"SOLANA_SWEEP_PLANNING_PAGE_SIZE, default=250"`
	// NodeTimeout bounds a single observation or fee-quote round trip.
	NodeTimeout time.Duration `env:"SOLANA_SWEEP_NODE_TIMEOUT, default=20s"`
	// BroadcastTimeout bounds the send itself, inside the lease.
	//
	// It must stay SHORTER than NodeTimeout. BroadcastInitial sends inside the
	// database transaction that holds the sweep session row FOR UPDATE, and a
	// concurrent reservation for a different item of the same session waits on
	// that row inside its own NodeTimeout budget. A broadcast allowed to outlast
	// that budget starves reservations on an otherwise healthy lane.
	BroadcastTimeout time.Duration `env:"SOLANA_SWEEP_BROADCAST_TIMEOUT, default=15s"`

	// LamportsPerSignature is the cluster's base fee, and a consolidation pays it
	// TWICE — once for the treasury as fee payer and once for the deposit wallet
	// as authority.
	//
	// It is settable rather than compiled in because it is a cluster governance
	// parameter, and SolanaFeePolicyDigest hashes it: changing it makes plans
	// quoted before and after correctly non-comparable rather than silently
	// claiming one policy.
	LamportsPerSignature int64 `env:"SOLANA_SWEEP_LAMPORTS_PER_SIGNATURE, default=5000"`

	// ObservationMaxAge is how stale a balance observation may be when a plan
	// commits against it.
	ObservationMaxAge time.Duration `env:"SOLANA_SWEEP_OBSERVATION_MAX_AGE, default=2m"`
	// ReferenceMaxBlockGap is how far the chain may have moved past the block an
	// observation was taken at.
	//
	// It is counted in the canonical scanner's own POSITION, which on this chain
	// is a SLOT — allocated every ~400ms whether or not its leader produces. So
	// the default is much larger than EVM's 12 and Tron's 20: 150 slots is about
	// a minute of wall clock, comfortably inside the two-minute observation age
	// above, and a smaller number would expire observations during an ordinary
	// run of skipped slots.
	ReferenceMaxBlockGap int64 `env:"SOLANA_SWEEP_REFERENCE_MAX_BLOCK_GAP, default=150"`
	// ProviderQuoteMaxAge is how stale a fee quote may be at commit.
	ProviderQuoteMaxAge time.Duration `env:"SOLANA_SWEEP_PROVIDER_QUOTE_MAX_AGE, default=15s"`

	SessionPollInterval  time.Duration `env:"SOLANA_SWEEP_SESSION_POLL_INTERVAL, default=5m"`
	PlanningPollInterval time.Duration `env:"SOLANA_SWEEP_PLANNING_POLL_INTERVAL, default=30s"`
	ReservePollInterval  time.Duration `env:"SOLANA_SWEEP_RESERVE_POLL_INTERVAL, default=10s"`
	// BroadcastPollInterval is deliberately short. A Solana blockhash is accepted
	// for roughly 150 blocks — about a minute — and a signed consolidation that
	// waits for its send burns most of that window in the queue.
	BroadcastPollInterval  time.Duration `env:"SOLANA_SWEEP_BROADCAST_POLL_INTERVAL, default=5s"`
	SettlementPollInterval time.Duration `env:"SOLANA_SWEEP_SETTLEMENT_POLL_INTERVAL, default=15s"`
	RecoveryPollInterval   time.Duration `env:"SOLANA_SWEEP_RECOVERY_POLL_INTERVAL, default=15s"`
}

// WorkerConfig projects the task config onto the worker's own bounds, so the two
// cannot drift apart at the call site.
func (config SolanaSweepTaskConfig) WorkerConfig() SolanaSweepWorkerConfig {
	return SolanaSweepWorkerConfig{
		Owner:            config.Owner,
		LeaseDuration:    config.LeaseDuration,
		PlanningPageSize: config.PlanningPageSize,
		NodeTimeout:      config.NodeTimeout,
		BroadcastTimeout: config.BroadcastTimeout,
	}
}

// Tasks returns the durable loops that make a Solana consolidation lane run.
//
// Six names, one per stage, rather than one loop calling six functions in order.
// The stages progress at different rates and fail independently: a cluster slow
// to answer a balance read must not stop settlement from closing legs whose
// transactions already confirmed, and a wedged reservation must not stop
// recovery from routing a crashed send.
//
// There is no expiry loop here, and that absence is deliberate rather than
// forgotten — see docs/V1-DEFINITION-OF-DONE.md. The Tron lane's
// `expired_unsent` exit is gated by protect_evm_sweep_leg_execution, whose
// no-send proof reads tron_sweep_transaction_intents by name, so a Solana leg
// cannot reach that terminal until that trigger learns this family's proof (a
// blockhash horizon compared against an observed cluster height, which no clock
// and no slot number can supply). Scheduling a loop that could only ever be
// refused would spin on rows it can never terminalise.
func (w *SolanaSweepWorker) Tasks(config SolanaSweepTaskConfig) []tasks.Task {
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
	// it makes; otherwise a slow cluster reads as a hung task and the supervisor
	// restarts work that was progressing.
	broadcastTimeout := config.LeaseDuration + config.BroadcastTimeout
	reserveTimeout := config.LeaseDuration + 2*config.NodeTimeout

	return []tasks.Task{
		{
			Name: "canonical-solana-sweep-session", Timeout: time.Minute,
			CycleDelay: &session, Do: w.QueueSolanaSweepSessions,
		},
		{
			Name: "canonical-solana-sweep-planning", Timeout: 2 * time.Minute,
			CycleDelay: &planning, Do: w.PlanNext,
		},
		{
			Name: "canonical-solana-sweep-reserve", Timeout: reserveTimeout,
			CycleDelay: &reserve, Do: w.ReserveNext,
		},
		{
			Name: "canonical-solana-sweep-broadcast", Timeout: broadcastTimeout,
			CycleDelay: &broadcast, Do: w.ProcessNext,
		},
		{
			Name: "canonical-solana-sweep-settlement", Timeout: time.Minute,
			CycleDelay: &settlement, Do: w.SettleNext,
		},
		{
			Name: "canonical-solana-sweep-recovery", Timeout: time.Minute,
			CycleDelay: &recovery, Do: w.RecoverExpired,
		},
	}
}

// TaskNames is what this lane actually schedules, DERIVED from Tasks rather than
// restated beside it.
//
// Derived on purpose. A hand-maintained list falls behind the lane it describes
// — this project shipped a withdrawal lane whose settlement loop was missing
// from its own name list — and the coverage check reading that list would then
// refuse every start with no clue why.
func (w *SolanaSweepWorker) TaskNames(config SolanaSweepTaskConfig) []string {
	scheduled := w.Tasks(config)
	names := make([]string, 0, len(scheduled))
	for _, task := range scheduled {
		names = append(names, task.Name)
	}
	return names
}
