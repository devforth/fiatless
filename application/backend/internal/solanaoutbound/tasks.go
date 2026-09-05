package solanaoutbound

import (
	"context"
	"errors"
	"time"

	"fiatless/internal/outbound"
	"fiatless/internal/tasks"
)

// TaskConfig bounds the recurring outbound loops.
type TaskConfig struct {
	Enabled bool   `env:"SOLANA_OUTBOUND_ENABLED, default=false"`
	Owner   string `env:"SOLANA_OUTBOUND_OWNER"`

	LeaseDuration time.Duration `env:"SOLANA_OUTBOUND_LEASE_DURATION, default=90s"`
	RetryDelay    time.Duration `env:"SOLANA_OUTBOUND_RETRY_DELAY, default=5s"`
	// FeeLamports is the transaction fee. Solana's base fee is 5000 lamports per
	// signature; a single-signature transfer pays exactly that.
	FeeLamports int64 `env:"SOLANA_OUTBOUND_FEE_LAMPORTS, default=5000"`

	BroadcastPollInterval time.Duration `env:"SOLANA_OUTBOUND_BROADCAST_POLL_INTERVAL, default=5s"`
	// RecoveryPollInterval must be well under the blockhash lifetime. A Solana
	// blockhash expires after 150 blocks — roughly a minute — and a withdrawal
	// whose send failed sits idle until recovery notices, so a slow loop wastes
	// most of every window.
	RecoveryPollInterval   time.Duration `env:"SOLANA_OUTBOUND_RECOVERY_POLL_INTERVAL, default=10s"`
	SettlementPollInterval time.Duration `env:"SOLANA_OUTBOUND_SETTLEMENT_POLL_INTERVAL, default=10s"`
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
		Chain:              "solana",
		BroadcastTimeout:   config.LeaseDuration,
		BroadcastInterval:  config.BroadcastPollInterval,
		RecoveryInterval:   config.RecoveryPollInterval,
		SettlementInterval: config.SettlementPollInterval,
		ProcessNext:        w.ProcessNext, Recover: w.RecoverExpired, Settle: w.SettleNext,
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
