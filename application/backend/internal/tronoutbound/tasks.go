package tronoutbound

import (
	"time"

	"fiatless/internal/outbound"
	"fiatless/internal/tasks"
)

// TaskConfig bounds the two recurring outbound loops.
type TaskConfig struct {
	// Enabled gates Tron withdrawals. Default off, like every money path.
	Enabled bool `env:"TRON_OUTBOUND_ENABLED, default=false"`
	// Owner identifies this replica in the withdrawal lease.
	Owner string `env:"TRON_OUTBOUND_OWNER"`
	// LeaseDuration must outlive one sign-and-send cycle.
	LeaseDuration time.Duration `env:"TRON_OUTBOUND_LEASE_DURATION, default=120s"`
	// ExpirationWindow is how long a signed transaction stays includable. It
	// must be shorter than the lease: a transaction that outlives its own lease
	// could be re-signed by another replica while still spendable.
	ExpirationWindow time.Duration `env:"TRON_OUTBOUND_EXPIRATION_WINDOW, default=60s"`
	// MaximumFeeSun is the native ceiling held for one send. Tron charges
	// bandwidth and energy in TRX, and the hold must cover the worst case.
	MaximumFeeSun int64 `env:"TRON_OUTBOUND_MAX_FEE_SUN, default=10000000"`
	// FeeLimitSun caps energy on a TRC-20 call.
	FeeLimitSun int64 `env:"TRON_OUTBOUND_FEE_LIMIT_SUN, default=15000000"`
	// RetryDelay defers the next attempt after a proven non-send.
	RetryDelay time.Duration `env:"TRON_OUTBOUND_RETRY_DELAY, default=30s"`

	BroadcastPollInterval  time.Duration `env:"TRON_OUTBOUND_BROADCAST_POLL_INTERVAL, default=5s"`
	RecoveryPollInterval   time.Duration `env:"TRON_OUTBOUND_RECOVERY_POLL_INTERVAL, default=30s"`
	BroadcastTimeout       time.Duration `env:"TRON_OUTBOUND_BROADCAST_TIMEOUT, default=45s"`
	SettlementPollInterval time.Duration `env:"TRON_OUTBOUND_SETTLEMENT_POLL_INTERVAL, default=15s"`
}

// Tasks returns the three durable loops: sign-and-send forward progress,
// recovery of a send whose outcome was never learned, and settlement. The
// broadcast task must be allowed to outlive its own lease acquisition plus the
// send, or a slow node would look like a hung task.
func (w *Worker) Tasks(config TaskConfig) []tasks.Task {
	if w == nil {
		return nil
	}
	return outbound.Tasks(outbound.Loops{
		Chain:              "tron",
		BroadcastTimeout:   config.LeaseDuration + config.BroadcastTimeout,
		BroadcastInterval:  config.BroadcastPollInterval,
		RecoveryInterval:   config.RecoveryPollInterval,
		SettlementInterval: config.SettlementPollInterval,
		ProcessNext:        w.ProcessNext, Recover: w.RecoverExpired, Settle: w.SettleNext,
	})
}

// TaskNames is what this lane actually schedules, derived from Tasks.
func (w *Worker) TaskNames(config TaskConfig) []string {
	return outbound.TaskNames(w.Tasks(config))
}
