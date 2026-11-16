package tronoutbound

import (
	"math/big"
	"time"

	"fiatless/internal/outbound"
	"fiatless/internal/tasks"

	"github.com/google/uuid"
)

type TaskConfig struct {
	Enabled bool `env:"TRON_OUTBOUND_ENABLED, default=false"`
	// The fee held per send; at least a TRC-20 call's fee limit plus its bandwidth.
	MaximumFeeSun int64 `env:"TRON_OUTBOUND_MAX_FEE_SUN, default=15400000"`
	// The most a TRC-20 payout may sign as its fee limit; it signs what its transfer needs at today's price.
	FeeLimitSun  int64         `env:"TRON_OUTBOUND_FEE_LIMIT_SUN, default=15000000"`
	PollInterval time.Duration `env:"TRON_OUTBOUND_POLL_INTERVAL, default=15s"`
}

const (
	Owner = "fiatless-tron-outbound"
	// LeaseDuration must outlive one sign-and-send cycle.
	LeaseDuration = 120 * time.Second
	// Shorter than the lease, or another replica could re-sign a still-spendable transaction.
	ExpirationWindow = 60 * time.Second
	RetryDelay       = 30 * time.Second
	// broadcastTimeout is the send itself, on top of the lease acquisition.
	broadcastTimeout = 45 * time.Second
	providerID       = "tron-grpc"
)

func (config TaskConfig) WorkerConfig(networkID uuid.UUID) WorkerConfig {
	return WorkerConfig{
		Owner: Owner, NetworkIDs: []uuid.UUID{networkID},
		LeaseDuration: LeaseDuration, ExpirationWindow: ExpirationWindow,
		MaximumFeeSun: big.NewInt(config.MaximumFeeSun), FeeLimitSun: config.FeeLimitSun,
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
		PollInterval:     config.PollInterval,
		ProcessNext:      w.ProcessNext, Recover: w.RecoverExpired, Settle: w.SettleNext,
	})
}

func (w *Worker) TaskNames(config TaskConfig) []string {
	return outbound.TaskNames(w.Tasks(config))
}
