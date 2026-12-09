package bitcoinoutbound

import (
	"cmp"
	"context"
	"errors"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/tasks"

	"github.com/google/uuid"
)

type TaskConfig struct {
	Enabled bool `env:"BITCOIN_OUTBOUND_ENABLED, default=false"`

	ConfirmationTarget int   `env:"BITCOIN_OUTBOUND_CONFIRMATION_TARGET, default=6"`
	MinimumSatPerVByte int64 `env:"BITCOIN_OUTBOUND_MIN_FEE_RATE, default=2"`
	MaximumSatPerVByte int64 `env:"BITCOIN_OUTBOUND_MAX_FEE_RATE, default=500"`

	// Tests only: zero polls every pollInterval.
	PollInterval time.Duration
}

const (
	Owner = "fiatless-bitcoin-outbound"
	// LeaseDuration must outlive one sign-and-send cycle.
	LeaseDuration = 120 * time.Second
	// The UTXO hold, not an expiry; must be at least LeaseDuration.
	CoinLeaseDuration = 600 * time.Second
	RetryDelay        = 30 * time.Second
	pollInterval      = 30 * time.Second
	providerID        = "bitcoin-core-rpc"
)

func (config TaskConfig) WorkerConfig(networkID uuid.UUID) WorkerConfig {
	return WorkerConfig{
		Owner: Owner, NetworkIDs: []uuid.UUID{networkID},
		LeaseDuration: LeaseDuration, CoinLeaseDuration: CoinLeaseDuration,
		RetryDelay: RetryDelay, ProviderID: providerID,
	}
}

// No recovery loop: Broadcast requeues, and ProcessNext closes a send a crash stranded and the next claim re-sends it.
func (w *Worker) Tasks(config TaskConfig) []tasks.Task {
	if w == nil {
		return nil
	}
	return outbound.Tasks(outbound.Loops{
		Chain:            "bitcoin",
		BroadcastTimeout: LeaseDuration,
		PollInterval:     cmp.Or(config.PollInterval, pollInterval),
		ProcessNext:      w.ProcessNext, Settle: w.SettleNext,
	})
}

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

func (w *Worker) TaskNames(config TaskConfig) []string {
	return outbound.TaskNames(w.Tasks(config))
}
