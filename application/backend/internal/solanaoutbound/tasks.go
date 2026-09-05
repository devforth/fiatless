package solanaoutbound

import (
	"context"
	"errors"
	"time"

	"fiatless/internal/outbound"
	"fiatless/internal/tasks"

	"github.com/google/uuid"
)

// TaskConfig is the deployment-owned part of the withdrawal lane; the lease
// and the retry delay are the constants below.
type TaskConfig struct {
	Enabled bool `env:"SOLANA_OUTBOUND_ENABLED, default=false"`
	// FeeLamports is the transaction fee: Solana's base fee is 5000 per signature.
	FeeLamports int64 `env:"SOLANA_OUTBOUND_FEE_LAMPORTS, default=5000"`
	// PollInterval paces recovery and settlement; sign-and-send runs at a third
	// of it. It must stay well under the ~1 minute blockhash lifetime.
	PollInterval time.Duration `env:"SOLANA_OUTBOUND_POLL_INTERVAL, default=15s"`
}

const (
	// Owner identifies this lane in the withdrawal lease.
	Owner = "fiatless-solana-outbound"
	// LeaseDuration must outlive one sign-and-send cycle.
	LeaseDuration = 90 * time.Second
	// RetryDelay defers the next attempt after a proven non-send.
	RetryDelay = 5 * time.Second
	providerID = "solana-jsonrpc"
)

// WorkerConfig projects the lane's config onto the worker's own bounds.
func (config TaskConfig) WorkerConfig(networkID uuid.UUID) WorkerConfig {
	return WorkerConfig{
		Owner: Owner, NetworkIDs: []uuid.UUID{networkID},
		LeaseDuration: LeaseDuration, FeeLamports: config.FeeLamports,
		RetryDelay: RetryDelay, ProviderID: providerID,
	}
}

// Tasks returns the three durable loops: sign-and-send, recovery, and
// settlement. Solana needs a recovery loop because a failed send is held in
// `signing` until its blockhash ages out; the window is about a minute, hence
// a poll interval in seconds.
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

// SettleNext absorbs the ordinary idle outcome.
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

// TaskNames is what this lane actually schedules, derived from Tasks.
func (w *Worker) TaskNames(config TaskConfig) []string {
	return outbound.TaskNames(w.Tasks(config))
}
