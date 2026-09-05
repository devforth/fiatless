package tronoutbound

import (
	"math/big"
	"time"

	"fiatless/internal/outbound"
	"fiatless/internal/tasks"

	"github.com/google/uuid"
)

// TaskConfig is the deployment-owned part of the withdrawal lane. The lease,
// expiration window and retry delay are constants because each must satisfy
// an inequality NewWorker enforces.
type TaskConfig struct {
	// Enabled gates Tron withdrawals; default off.
	Enabled bool `env:"TRON_OUTBOUND_ENABLED, default=false"`
	// MaximumFeeSun is the native ceiling held for one send; it must cover the worst case.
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
	// ExpirationWindow must be shorter than the lease, or another replica could
	// re-sign a still-spendable transaction.
	ExpirationWindow = 60 * time.Second
	// RetryDelay defers the next attempt after a proven non-send.
	RetryDelay = 30 * time.Second
	// broadcastTimeout is the send itself, on top of the lease acquisition.
	broadcastTimeout = 45 * time.Second
	providerID       = "tron-grpc"
)

// WorkerConfig projects the lane's config onto the worker's own bounds.
func (config TaskConfig) WorkerConfig(networkID uuid.UUID) WorkerConfig {
	return WorkerConfig{
		Owner: Owner, NetworkIDs: []uuid.UUID{networkID},
		LeaseDuration: LeaseDuration, ExpirationWindow: ExpirationWindow,
		MaximumFeeSun: big.NewInt(config.MaximumFeeSun), FeeLimitSun: config.FeeLimitSun,
		RetryDelay: RetryDelay, ProviderID: providerID,
	}
}

// Tasks returns the three durable loops: sign-and-send, recovery, and
// settlement. The broadcast timeout must outlive lease acquisition plus the send.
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
