package evmsweep

import (
	"time"

	"fiatless/internal/tasks"
)

// TronSweepTaskConfig bounds the six recurring sweep loops.
//
// Every interval is separately settable because the loops have genuinely
// different costs. Queueing and planning touch only the database. Reservation
// makes two node round trips per item. Broadcast signs. Settlement and
// expiration are database-only again. Forcing them onto one cadence would either
// hammer the node or leave a wedged fee hold sitting for the slowest interval.
type TronSweepTaskConfig struct {
	// Enabled gates Tron sweeping. Default off, like every money path.
	Enabled bool `env:"TRON_SWEEP_ENABLED, default=false"`
	// Owner identifies this replica in every sweep lease it takes.
	Owner string `env:"TRON_SWEEP_OWNER"`
	// LeaseDuration must outlive one claim-sign-broadcast cycle.
	LeaseDuration time.Duration `env:"TRON_SWEEP_LEASE_DURATION, default=120s"`
	// PlanningPageSize bounds how many deposit wallets one planning tick enrols.
	PlanningPageSize int `env:"TRON_SWEEP_PLANNING_PAGE_SIZE, default=250"`
	// NodeTimeout bounds a single observation or fee-quote round trip.
	NodeTimeout time.Duration `env:"TRON_SWEEP_NODE_TIMEOUT, default=20s"`
	// BroadcastTimeout bounds the send itself, inside the lease.
	//
	// It must stay SHORTER than NodeTimeout. BroadcastInitial sends inside the
	// database transaction that holds the sweep session row FOR UPDATE, and a
	// concurrent reservation for a different item of the same session waits on
	// that row inside its own NodeTimeout budget. A broadcast allowed to outlast
	// that budget starves reservations on an otherwise healthy lane.
	BroadcastTimeout time.Duration `env:"TRON_SWEEP_BROADCAST_TIMEOUT, default=15s"`

	// ObservationMaxAge is how stale a balance observation may be when a plan
	// commits against it.
	ObservationMaxAge time.Duration `env:"TRON_SWEEP_OBSERVATION_MAX_AGE, default=2m"`
	// ReferenceMaxBlockGap is how far the chain may have moved past the block an
	// observation was taken at.
	//
	// The default is higher than EVM's 12 because it is counted in BLOCKS and
	// Tron produces one every three seconds: 12 blocks is 36 seconds of slack,
	// which a single slow node round trip can exhaust. Twenty blocks is a minute,
	// comfortably inside the two-minute observation age above.
	ReferenceMaxBlockGap int64 `env:"TRON_SWEEP_REFERENCE_MAX_BLOCK_GAP, default=20"`
	// ProviderQuoteMaxAge is how stale a fee quote may be at commit.
	ProviderQuoteMaxAge time.Duration `env:"TRON_SWEEP_PROVIDER_QUOTE_MAX_AGE, default=15s"`

	SessionPollInterval    time.Duration `env:"TRON_SWEEP_SESSION_POLL_INTERVAL, default=5m"`
	PlanningPollInterval   time.Duration `env:"TRON_SWEEP_PLANNING_POLL_INTERVAL, default=30s"`
	ReservePollInterval    time.Duration `env:"TRON_SWEEP_RESERVE_POLL_INTERVAL, default=10s"`
	BroadcastPollInterval  time.Duration `env:"TRON_SWEEP_BROADCAST_POLL_INTERVAL, default=5s"`
	SettlementPollInterval time.Duration `env:"TRON_SWEEP_SETTLEMENT_POLL_INTERVAL, default=15s"`
	RecoveryPollInterval   time.Duration `env:"TRON_SWEEP_RECOVERY_POLL_INTERVAL, default=30s"`
	ExpiryPollInterval     time.Duration `env:"TRON_SWEEP_EXPIRY_POLL_INTERVAL, default=60s"`
}

// WorkerConfig projects the task config onto the worker's own bounds, so the two
// cannot drift apart at the call site.
func (config TronSweepTaskConfig) WorkerConfig() TronSweepWorkerConfig {
	return TronSweepWorkerConfig{
		Owner:            config.Owner,
		LeaseDuration:    config.LeaseDuration,
		PlanningPageSize: config.PlanningPageSize,
		NodeTimeout:      config.NodeTimeout,
		BroadcastTimeout: config.BroadcastTimeout,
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
	session := config.SessionPollInterval
	planning := config.PlanningPollInterval
	reserve := config.ReservePollInterval
	broadcast := config.BroadcastPollInterval
	settlement := config.SettlementPollInterval
	recovery := config.RecoveryPollInterval
	expiry := config.ExpiryPollInterval

	// Each node-touching task is allowed to outlive its own lease plus the call
	// it makes; otherwise a slow node reads as a hung task and the supervisor
	// restarts work that was progressing.
	broadcastTimeout := config.LeaseDuration + config.BroadcastTimeout
	reserveTimeout := config.LeaseDuration + 2*config.NodeTimeout

	return []tasks.Task{
		{
			Name: "canonical-tron-sweep-session", Timeout: time.Minute,
			CycleDelay: &session, Do: w.QueueTronSweepSessions,
		},
		{
			Name: "canonical-tron-sweep-planning", Timeout: 2 * time.Minute,
			CycleDelay: &planning, Do: w.PlanNext,
		},
		{
			Name: "canonical-tron-sweep-reserve", Timeout: reserveTimeout,
			CycleDelay: &reserve, Do: w.ReserveNext,
		},
		{
			Name: "canonical-tron-sweep-broadcast", Timeout: broadcastTimeout,
			CycleDelay: &broadcast, Do: w.ProcessNext,
		},
		{
			Name: "canonical-tron-sweep-settlement", Timeout: time.Minute,
			CycleDelay: &settlement, Do: w.SettleNext,
		},
		{
			Name: "canonical-tron-sweep-recovery", Timeout: time.Minute,
			CycleDelay: &recovery, Do: w.RecoverExpired,
		},
		{
			// The task that returns a wedged fee hold to the project. It is
			// separate from recovery because the two answer different questions:
			// recovery asks "did this worker crash mid-send", expiry asks "can
			// these bytes still be included at all".
			Name: "canonical-tron-sweep-expiry", Timeout: time.Minute,
			CycleDelay: &expiry, Do: w.TerminaliseExpired,
		},
	}
}

// TronSweepTaskNames lists every task Tasks emits, in order. ValidateTasks uses
// it so the expected set is stated once rather than restated at the call site,
// where a name could drift and a missing loop would go unnoticed.
func TronSweepTaskNames() []string {
	return []string{
		"canonical-tron-sweep-session",
		"canonical-tron-sweep-planning",
		"canonical-tron-sweep-reserve",
		"canonical-tron-sweep-broadcast",
		"canonical-tron-sweep-settlement",
		"canonical-tron-sweep-recovery",
		"canonical-tron-sweep-expiry",
	}
}
