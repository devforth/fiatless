package tronoutbound

import (
	"math/big"
	"time"

	"fiatless/internal/outbound"
	"fiatless/internal/tasks"

	"github.com/google/uuid"
)

// TaskConfig is the deployment-owned part of the withdrawal lane: the switch,
// the fee ceilings and one cadence. The lease, the expiration window and the
// retry delay are the constants below, because each has to satisfy an
// inequality NewWorker enforces and a deployment could set one without the
// others.
type TaskConfig struct {
	// Enabled gates Tron withdrawals. Default off, like every money path.
	Enabled bool `env:"TRON_OUTBOUND_ENABLED, default=false"`
	// MaximumFeeSun is the native ceiling held for one send. Tron charges
	// bandwidth and energy in TRX, and the hold must cover the worst case.
	MaximumFeeSun int64 `env:"TRON_OUTBOUND_MAX_FEE_SUN, default=10000000"`
	// FeeLimitSun caps energy on a TRC-20 call.
	FeeLimitSun int64 `env:"TRON_OUTBOUND_FEE_LIMIT_SUN, default=15000000"`
	// PollInterval paces recovery and settlement; sign-and-send runs at a
	// third of it.
	PollInterval time.Duration `env:"TRON_OUTBOUND_POLL_INTERVAL, default=15s"`
}

const (
	// Owner identifies this lane in the withdrawal lease.
	Owner = "fiatless-tron-outbound"
	// LeaseDuration must outlive one sign-and-send cycle.
	LeaseDuration = 120 * time.Second
	// ExpirationWindow is how long a signed transaction stays includable. It
	// must be shorter than the lease: a transaction that outlives its own lease
	// could be re-signed by another replica while still spendable.
	ExpirationWindow = 60 * time.Second
	// RetryDelay defers the next attempt after a proven non-send.
	RetryDelay = 30 * time.Second
	// broadcastTimeout is the send itself, on top of the lease acquisition.
	broadcastTimeout = 45 * time.Second
	providerID       = "tron-grpc"
)

// WorkerConfig projects the lane's config onto the worker's own bounds, so the
// two cannot drift apart at the call site.
func (config TaskConfig) WorkerConfig(networkID uuid.UUID) WorkerConfig {
	return WorkerConfig{
		Owner: Owner, NetworkIDs: []uuid.UUID{networkID},
		LeaseDuration: LeaseDuration, ExpirationWindow: ExpirationWindow,
		MaximumFeeSun: big.NewInt(config.MaximumFeeSun), FeeLimitSun: config.FeeLimitSun,
		RetryDelay: RetryDelay, ProviderID: providerID,
	}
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
		Chain:            "tron",
		BroadcastTimeout: LeaseDuration + broadcastTimeout,
		PollInterval:     config.PollInterval,
		ProcessNext:      w.ProcessNext, Recover: w.RecoverExpired, Settle: w.SettleNext,
	})
}

// TaskNames is what this lane actually schedules, derived from Tasks.
func (w *Worker) TaskNames(config TaskConfig) []string {
	return outbound.TaskNames(w.Tasks(config))
}
