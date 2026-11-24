package xrploutbound

import (
	"cmp"
	"context"
	"errors"
	"time"

	"fiatless/internal/outbound"
	"fiatless/internal/tasks"

	"github.com/google/uuid"
)

type TaskConfig struct {
	Enabled bool `env:"XRPL_OUTBOUND_ENABLED, default=false"`
	// Payouts and sweeps both pay it. The base fee is 10 drops; the default leaves headroom for load-based escalation.
	FeeDrops int64 `env:"XRPL_OUTBOUND_FEE_DROPS, default=20"`
	// Tests only: zero polls every pollInterval.
	PollInterval time.Duration
}

const (
	Owner = "fiatless-xrpl-outbound"
	// LeaseDuration must outlive one sign-and-send cycle.
	LeaseDuration = 120 * time.Second
	RetryDelay    = 15 * time.Second
	pollInterval  = 15 * time.Second
	// Includable for this many ledgers (~4 s each); ck_xrpl_transaction_intents_window caps it at 256.
	LedgerWindow uint32 = 20
	// broadcastTimeout is the submit itself, on top of the lease acquisition.
	broadcastTimeout = 30 * time.Second
	providerID       = "xrpl-jsonrpc"
)

func (config TaskConfig) WorkerConfig(networkID uuid.UUID) WorkerConfig {
	return WorkerConfig{
		Owner: Owner, NetworkIDs: []uuid.UUID{networkID},
		LeaseDuration: LeaseDuration, LedgerWindow: LedgerWindow,
		FeeDrops: config.FeeDrops, RetryDelay: RetryDelay, ProviderID: providerID,
	}
}

// Recovery frees an ambiguous send on the chain's absence proof, never on a timer.
func (w *Worker) Tasks(config TaskConfig) []tasks.Task {
	if w == nil {
		return nil
	}
	return outbound.Tasks(outbound.Loops{
		Chain:            "xrpl",
		BroadcastTimeout: LeaseDuration + broadcastTimeout,
		PollInterval:     cmp.Or(config.PollInterval, pollInterval),
		ProcessNext:      w.ProcessNext, Recover: w.Recover, Settle: w.SettleNext,
	})
}

func (w *Worker) Recover(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidWorker
	}
	err := w.store.Recover(ctx, w.config.Owner, w.config.NetworkIDs, w.config.RetryDelay,
		func(ctx context.Context) (AccountState, error) { return w.node.AccountState(ctx, w.signer.Address()) })
	if errors.Is(err, ErrNothingToRecover) {
		return nil
	}
	return err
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
