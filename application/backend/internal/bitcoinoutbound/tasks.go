package bitcoinoutbound

import (
	"context"
	"errors"
	"time"

	"fiatless/internal/outbound"
	"fiatless/internal/tasks"

	"github.com/google/uuid"
)

// TaskConfig is the deployment-owned part of the withdrawal lane: the switch,
// the fee policy and one cadence; the timing bounds are constants below.
type TaskConfig struct {
	// Enabled gates Bitcoin withdrawals. Default off, like every money path.
	Enabled bool `env:"BITCOIN_OUTBOUND_ENABLED, default=false"`

	// Fee policy. The ceiling refuses rather than clamps.
	ConfirmationTarget int   `env:"BITCOIN_OUTBOUND_CONFIRMATION_TARGET, default=6"`
	MinimumSatPerVByte int64 `env:"BITCOIN_OUTBOUND_MIN_FEE_RATE, default=2"`
	MaximumSatPerVByte int64 `env:"BITCOIN_OUTBOUND_MAX_FEE_RATE, default=500"`

	// PollInterval paces settlement; sign-and-send runs at a third of it.
	PollInterval time.Duration `env:"BITCOIN_OUTBOUND_POLL_INTERVAL, default=30s"`
}

const (
	// Owner identifies this lane in the withdrawal lease.
	Owner = "fiatless-bitcoin-outbound"
	// LeaseDuration must outlive one sign-and-send cycle.
	LeaseDuration = 120 * time.Second
	// CoinLeaseDuration is the UTXO hold, not an expiry; at least LeaseDuration.
	CoinLeaseDuration = 600 * time.Second
	// RetryDelay defers the next claim after a rejected or unknown send.
	RetryDelay = 30 * time.Second
	providerID = "bitcoin-core-rpc"
)

// WorkerConfig projects the lane's config onto the worker's own bounds.
func (config TaskConfig) WorkerConfig(networkID uuid.UUID) WorkerConfig {
	return WorkerConfig{
		Owner: Owner, NetworkIDs: []uuid.UUID{networkID},
		LeaseDuration: LeaseDuration, CoinLeaseDuration: CoinLeaseDuration,
		RetryDelay: RetryDelay, ProviderID: providerID,
	}
}

// Tasks returns the two durable loops: sign-and-send, and settlement. There is
// no recovery loop: a rejected or unknown send requeues inside Broadcast, and
// the crash between send and outcome is one query at the top of ProcessNext.
func (w *Worker) Tasks(config TaskConfig) []tasks.Task {
	if w == nil {
		return nil
	}
	return outbound.Tasks(outbound.Loops{
		Chain:            "bitcoin",
		BroadcastTimeout: LeaseDuration,
		PollInterval:     config.PollInterval,
		ProcessNext:      w.ProcessNext, Settle: w.SettleNext,
	})
}

// SettleNext is the worker's settlement step; nothing-to-settle is absorbed.
func (w *Worker) SettleNext(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidWorker
	}
	err := w.store.SettleNext(ctx, w.config.Owner)
	if errors.Is(err, ErrNothingToSettle) {
		return nil
	}
	return err
}

// TaskNames is what this lane actually schedules, derived from Tasks.
func (w *Worker) TaskNames(config TaskConfig) []string {
	return outbound.TaskNames(w.Tasks(config))
}
