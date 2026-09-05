package xrploutbound

import (
	"context"
	"errors"
	"time"

	"fiatless/internal/outbound"
	"fiatless/internal/tasks"

	"github.com/google/uuid"
)

// TaskConfig is the deployment-owned part of the withdrawal lane; the lease,
// the retry delay and the ledger window are the constants below.
type TaskConfig struct {
	Enabled bool `env:"XRPL_OUTBOUND_ENABLED, default=false"`
	// FeeDrops is what each transaction offers to burn; the base fee is 10
	// drops and the default leaves headroom for load-based escalation.
	FeeDrops int64 `env:"XRPL_OUTBOUND_FEE_DROPS, default=20"`
	// PollInterval paces recovery and settlement; sign-and-send runs at a
	// third of it.
	PollInterval time.Duration `env:"XRPL_OUTBOUND_POLL_INTERVAL, default=15s"`
}

const (
	// Owner identifies this lane in the withdrawal lease.
	Owner = "fiatless-xrpl-outbound"
	// LeaseDuration must outlive one sign-and-send cycle.
	LeaseDuration = 120 * time.Second
	// RetryDelay defers the next attempt after a proven non-send.
	RetryDelay = 15 * time.Second
	// LedgerWindow is how many ledgers the signed transaction stays includable
	// for: about four seconds each, so 20 is roughly 80 seconds.
	// ck_xrpl_transaction_intents_window caps it at 256.
	LedgerWindow uint32 = 20
	// broadcastTimeout is the submit itself, on top of the lease acquisition.
	broadcastTimeout = 30 * time.Second
	providerID       = "xrpl-jsonrpc"
)

// WorkerConfig projects the lane's config onto the worker's own bounds.
func (config TaskConfig) WorkerConfig(networkID uuid.UUID) WorkerConfig {
	return WorkerConfig{
		Owner: Owner, NetworkIDs: []uuid.UUID{networkID},
		LeaseDuration: LeaseDuration, LedgerWindow: LedgerWindow,
		FeeDrops: config.FeeDrops, RetryDelay: RetryDelay, ProviderID: providerID,
	}
}

// Tasks returns the three durable loops: sign-and-send, recovery, and
// settlement. Recovery frees an ambiguous send on the absence proof rather than
// a timer, and owns every other state a crash can leave, because they all
// resolve against one question: what the ingested chain says about the hashes
// this withdrawal signed.
func (w *Worker) Tasks(config TaskConfig) []tasks.Task {
	if w == nil {
		return nil
	}
	return outbound.Tasks(outbound.Loops{
		Chain:            "xrpl",
		BroadcastTimeout: LeaseDuration + broadcastTimeout,
		PollInterval:     config.PollInterval,
		ProcessNext:      w.ProcessNext, Recover: w.Recover, Settle: w.SettleNext,
	})
}

// Recover absorbs the ordinary idle outcome.
func (w *Worker) Recover(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidWorker
	}
	err := w.store.Recover(
		ctx, w.config.Owner, w.config.NetworkIDs, w.config.RetryDelay)
	if errors.Is(err, ErrNothingToRecover) {
		return nil
	}
	return err
}

// SettleNext absorbs the ordinary idle outcome.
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
