package tronoutbound

import (
	"cmp"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/tasks"

	"github.com/google/uuid"
)

type TaskConfig struct {
	Enabled bool `env:"TRON_OUTBOUND_ENABLED, default=false"`
	// The most a TRC-20 payout may sign as its fee limit; it signs what its transfer needs at today's price.
	FeeLimitSun int64 `env:"TRON_OUTBOUND_FEE_LIMIT_SUN, default=15000000"`
	// Tests only: zero polls every pollInterval.
	PollInterval time.Duration
}

const (
	Owner = "fiatless-tron-outbound"
	// LeaseDuration must outlive one sign-and-send cycle.
	LeaseDuration = 120 * time.Second
	// Shorter than the lease, or another replica could re-sign a still-spendable transaction.
	ExpirationWindow = 60 * time.Second
	RetryDelay       = 30 * time.Second
	pollInterval     = 15 * time.Second
	// broadcastTimeout is the send itself, on top of the lease acquisition.
	broadcastTimeout = 45 * time.Second
	providerID       = "tron-grpc"
)

func (config TaskConfig) WorkerConfig(networkID uuid.UUID) WorkerConfig {
	return WorkerConfig{
		Owner: Owner, NetworkIDs: []uuid.UUID{networkID},
		LeaseDuration: LeaseDuration, ExpirationWindow: ExpirationWindow,
		MaximumFeeSun: feeHoldSun(config.FeeLimitSun), FeeLimitSun: config.FeeLimitSun,
		RetryDelay: RetryDelay, ProviderID: providerID,
	}
}

func (w *Worker) Tasks(config TaskConfig) []tasks.Task {
	if w == nil {
		return nil
	}
	return outbound.Tasks(outbound.Loops{
		Chain:            "tron",
		BroadcastTimeout: LeaseDuration + broadcastTimeout,
		PollInterval:     cmp.Or(config.PollInterval, pollInterval),
		ProcessNext:      w.ProcessNext, Recover: w.RecoverExpired, Settle: w.SettleNext,
	})
}

func (w *Worker) TaskNames(config TaskConfig) []string {
	return outbound.TaskNames(w.Tasks(config))
}

// The sweep instance's owner; it signs for the payout's lifetime and caps a token sweep at the payouts' fee limit.
const SweepOwner = "fiatless-tron-sweep"

func (config TaskConfig) SweepWorkerConfig(networkID uuid.UUID) WorkerConfig {
	sweeps := config.WorkerConfig(networkID)
	sweeps.Owner = SweepOwner
	return sweeps
}

func (w *SweepWorker) Tasks(config TaskConfig) []tasks.Task {
	if w == nil {
		return nil
	}
	return outbound.Tasks(outbound.Loops{
		Chain:            "tron-sweep",
		BroadcastTimeout: LeaseDuration + broadcastTimeout,
		PollInterval:     cmp.Or(config.PollInterval, pollInterval),
		ProcessNext:      w.ProcessNext, Recover: w.RecoverExpired, Settle: w.SettleNext,
	})
}

func (w *SweepWorker) TaskNames(config TaskConfig) []string {
	return outbound.TaskNames(w.Tasks(config))
}
