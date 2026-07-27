package xrploutbound

import (
	"context"
	"errors"
	"time"

	"fiatless/internal/tasks"
)

// TaskConfig bounds the recurring outbound loops.
type TaskConfig struct {
	Enabled bool   `env:"XRPL_OUTBOUND_ENABLED, default=false"`
	Owner   string `env:"XRPL_OUTBOUND_OWNER"`

	LeaseDuration time.Duration `env:"XRPL_OUTBOUND_LEASE_DURATION, default=120s"`
	RetryDelay    time.Duration `env:"XRPL_OUTBOUND_RETRY_DELAY, default=15s"`
	// LedgerWindow is how many ledgers the signed transaction stays includable
	// for. XRPL closes a ledger about every four seconds, so 20 is roughly 80
	// seconds; migration 44 caps it at 256 because an unbounded window makes the
	// no-send proof unreachable in practice.
	LedgerWindow uint32 `env:"XRPL_OUTBOUND_LEDGER_WINDOW, default=20"`
	// FeeDrops is what each transaction offers to burn. XRPL's base fee is 10
	// drops; the default leaves headroom for load-based escalation.
	FeeDrops int64 `env:"XRPL_OUTBOUND_FEE_DROPS, default=20"`

	BroadcastPollInterval  time.Duration `env:"XRPL_OUTBOUND_BROADCAST_POLL_INTERVAL, default=5s"`
	SettlementPollInterval time.Duration `env:"XRPL_OUTBOUND_SETTLEMENT_POLL_INTERVAL, default=10s"`
	BroadcastTimeout       time.Duration `env:"XRPL_OUTBOUND_BROADCAST_TIMEOUT, default=30s"`
}

// Tasks returns the two durable loops: sign-and-send, and settlement.
//
// # Why there is no recovery loop
//
// XRPL is the only chain here with BOTH protections. The sequence is a nonce the
// network enforces, so a retry that reuses it is mutually exclusive with the
// original — which means a failed send can requeue immediately, inside Broadcast,
// with no sweep to write. And if the first DID land, the account's sequence has
// advanced, so the retry would carry a different one and migration 44 refuses it
// until the old ledger window closes. The database decides; no loop needed.
func (w *Worker) Tasks(config TaskConfig) []tasks.Task {
	if w == nil {
		return nil
	}
	broadcast := config.BroadcastPollInterval
	settlement := config.SettlementPollInterval
	return []tasks.Task{
		{
			Name:       "canonical-xrpl-withdrawal-broadcast",
			Timeout:    config.LeaseDuration + config.BroadcastTimeout,
			CycleDelay: &broadcast, Do: w.ProcessNext,
		},
		{
			Name: "canonical-xrpl-withdrawal-settlement", Timeout: time.Minute,
			CycleDelay: &settlement, Do: w.SettleNext,
		},
	}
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

// TaskNames is what this lane actually schedules, derived from Tasks rather
// than restated beside it.
//
// Derived on purpose. A hand-maintained list falls behind the lane it describes
// — this project shipped a withdrawal lane whose settlement loop was missing
// from its own name list — and a coverage check reading that list would then
// refuse every start with no clue why. Mapping over the real tasks makes the
// two unable to disagree.
func (w *Worker) TaskNames(config TaskConfig) []string {
	scheduled := w.Tasks(config)
	names := make([]string, 0, len(scheduled))
	for _, task := range scheduled {
		names = append(names, task.Name)
	}
	return names
}
