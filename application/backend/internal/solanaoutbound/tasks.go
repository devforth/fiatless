package solanaoutbound

import (
	"context"
	"errors"
	"time"

	"fiatless/internal/outbound"
	"fiatless/internal/tasks"

	"github.com/google/uuid"
)

// TaskConfig is the deployment-owned part of the withdrawal lane: the switch,
// the fee and one cadence. The lease and the retry delay are the constants
// below.
type TaskConfig struct {
	Enabled bool `env:"SOLANA_OUTBOUND_ENABLED, default=false"`
	// FeeLamports is the transaction fee. Solana's base fee is 5000 lamports per
	// signature; a single-signature transfer pays exactly that.
	FeeLamports int64 `env:"SOLANA_OUTBOUND_FEE_LAMPORTS, default=5000"`
	// PollInterval paces recovery and settlement; sign-and-send runs at a
	// third of it. It must stay well under the blockhash lifetime: a blockhash
	// expires after 150 blocks — roughly a minute — and a withdrawal whose send
	// failed sits idle until recovery notices.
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

// WorkerConfig projects the lane's config onto the worker's own bounds, so the
// two cannot drift apart at the call site.
func (config TaskConfig) WorkerConfig(networkID uuid.UUID) WorkerConfig {
	return WorkerConfig{
		Owner: Owner, NetworkIDs: []uuid.UUID{networkID},
		LeaseDuration: LeaseDuration, FeeLamports: config.FeeLamports,
		RetryDelay: RetryDelay, ProviderID: providerID,
	}
}

// Tasks returns the three durable loops: sign-and-send, recovery, and settlement.
//
// # Why this chain needs a recovery loop and XRPL does not
//
// Solana has no nonce. A retry takes a FRESH blockhash and is a second,
// independently includable transaction, so a failed send cannot simply requeue —
// the withdrawal is held in `signing` until its blockhash ages out, and only this
// loop can establish that. The window is about a minute, far shorter than Tron's,
// which is why the poll interval is seconds rather than tens of them.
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
