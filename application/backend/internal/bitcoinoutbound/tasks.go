package bitcoinoutbound

import (
	"context"
	"errors"
	"time"

	"fiatless/internal/tasks"
)

// TaskConfig bounds the recurring outbound loops.
type TaskConfig struct {
	// Enabled gates Bitcoin withdrawals. Default off, like every money path.
	Enabled bool   `env:"BITCOIN_OUTBOUND_ENABLED, default=false"`
	Owner   string `env:"BITCOIN_OUTBOUND_OWNER"`
	// LeaseDuration must outlive one sign-and-send cycle.
	LeaseDuration time.Duration `env:"BITCOIN_OUTBOUND_LEASE_DURATION, default=120s"`
	// CoinLeaseDuration is the UTXO hold. It is NOT an expiry for the signed
	// transaction — nothing expires on Bitcoin — and must be at least the
	// withdrawal lease so a hold cannot be reclaimed mid-signing.
	CoinLeaseDuration time.Duration `env:"BITCOIN_OUTBOUND_COIN_LEASE_DURATION, default=600s"`
	RetryDelay        time.Duration `env:"BITCOIN_OUTBOUND_RETRY_DELAY, default=30s"`

	// Fee policy. The ceiling REFUSES rather than clamps, because an estimate
	// that far out is evidence something is wrong with the node or the network.
	ConfirmationTarget int   `env:"BITCOIN_OUTBOUND_CONFIRMATION_TARGET, default=6"`
	MinimumSatPerVByte int64 `env:"BITCOIN_OUTBOUND_MIN_FEE_RATE, default=2"`
	MaximumSatPerVByte int64 `env:"BITCOIN_OUTBOUND_MAX_FEE_RATE, default=500"`

	BroadcastPollInterval  time.Duration `env:"BITCOIN_OUTBOUND_BROADCAST_POLL_INTERVAL, default=15s"`
	SettlementPollInterval time.Duration `env:"BITCOIN_OUTBOUND_SETTLEMENT_POLL_INTERVAL, default=30s"`
	BroadcastTimeout       time.Duration `env:"BITCOIN_OUTBOUND_BROADCAST_TIMEOUT, default=45s"`
}

// Tasks returns the two durable loops: sign-and-send, and settlement.
//
// # Why recovery is not a third loop, unlike Tron and Solana
//
// Those chains must wait out an expiry before a retry is safe, which is work on
// its own schedule. Bitcoin never waits: a rejected or unknown send requeues
// inside Broadcast itself, because the retry spends the SAME outpoints and the
// chain permits at most one transaction spending them to confirm.
//
// What does need recovering is the crash between the send and the write of its
// outcome, and that is one query — so ProcessNext does it at the top of the same
// loop rather than paying for a lane, a lease and a poll interval to find
// nothing on almost every cycle.
func (w *Worker) Tasks(config TaskConfig) []tasks.Task {
	if w == nil {
		return nil
	}
	broadcast := config.BroadcastPollInterval
	settlement := config.SettlementPollInterval
	return []tasks.Task{
		{
			Name:       "canonical-bitcoin-withdrawal-broadcast",
			Timeout:    config.LeaseDuration + config.BroadcastTimeout,
			CycleDelay: &broadcast, Do: w.ProcessNext,
		},
		{
			Name: "canonical-bitcoin-withdrawal-settlement", Timeout: time.Minute,
			CycleDelay: &settlement, Do: w.SettleNext,
		},
	}
}

// SettleNext is the worker's settlement step. Nothing-to-settle is the ordinary
// idle outcome, so it is absorbed rather than reported on every quiet cycle.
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
