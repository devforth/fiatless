package solanaoutbound

import (
	"context"
	"errors"
	"time"

	"fiatless/internal/outbound"
	"fiatless/internal/tasks"

	"github.com/google/uuid"
)

type TaskConfig struct {
	Enabled bool `env:"SOLANA_OUTBOUND_ENABLED, default=false"`
	// Solana's base fee is 5000 lamports per signature.
	FeeLamports int64 `env:"SOLANA_OUTBOUND_FEE_LAMPORTS, default=5000"`
	// Must stay well under the ~1 minute blockhash lifetime; sign-and-send runs at a third of it.
	PollInterval time.Duration `env:"SOLANA_OUTBOUND_POLL_INTERVAL, default=15s"`
}

const (
	Owner = "fiatless-solana-outbound"
	// LeaseDuration must outlive one sign-and-send cycle.
	LeaseDuration = 90 * time.Second
	RetryDelay    = 5 * time.Second
	providerID    = "solana-jsonrpc"
)

func (config TaskConfig) WorkerConfig(networkID uuid.UUID) WorkerConfig {
	return WorkerConfig{
		Owner: Owner, NetworkIDs: []uuid.UUID{networkID},
		LeaseDuration: LeaseDuration, FeeLamports: config.FeeLamports,
		RetryDelay: RetryDelay, ProviderID: providerID,
	}
}

// Recovery exists because a failed send is held in `signing` until its blockhash ages out.
func (w *Worker) Tasks(config TaskConfig) []tasks.Task {
	if w == nil {
		return nil
	}
	return outbound.Tasks(outbound.Loops{
		Chain:            "solana",
		BroadcastTimeout: LeaseDuration,
		PollInterval:     config.PollInterval,
		ProcessNext:      w.ProcessNext, Recover: w.RecoverExpired, Settle: w.SettleNext,
	})
}

// The store reports an idle queue as ErrStillLive, not outbound.ErrNothingToSettle.
func (w *Worker) SettleNext(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidWorker
	}
	err := w.store.SettleNext(ctx, w.config.Owner)
	if errors.Is(err, ErrStillLive) {
		return nil
	}
	return err
}

func (w *Worker) TaskNames(config TaskConfig) []string {
	return outbound.TaskNames(w.Tasks(config))
}
