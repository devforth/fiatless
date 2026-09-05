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
// the fee policy and one cadence. The lease, the coin hold and the retry delay
// are the constants below, because the hold has to outlive the lease and a
// deployment could set one without the other.
type TaskConfig struct {
	// Enabled gates Bitcoin withdrawals. Default off, like every money path.
	Enabled bool `env:"BITCOIN_OUTBOUND_ENABLED, default=false"`

	// Fee policy. The ceiling REFUSES rather than clamps, because an estimate
	// that far out is evidence something is wrong with the node or the network.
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
	// CoinLeaseDuration is the UTXO hold. It is NOT an expiry for the signed
	// transaction — nothing expires on Bitcoin — and must be at least the
	// withdrawal lease so a hold cannot be reclaimed mid-signing.
	CoinLeaseDuration = 600 * time.Second
	// RetryDelay defers the next claim after a rejected or unknown send.
	RetryDelay = 30 * time.Second
	providerID = "bitcoin-core-rpc"
)

// WorkerConfig projects the lane's config onto the worker's own bounds, so the
// two cannot drift apart at the call site.
func (config TaskConfig) WorkerConfig(networkID uuid.UUID) WorkerConfig {
	return WorkerConfig{
		Owner: Owner, NetworkIDs: []uuid.UUID{networkID},
		LeaseDuration: LeaseDuration, CoinLeaseDuration: CoinLeaseDuration,
		RetryDelay: RetryDelay, ProviderID: providerID,
	}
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
	return outbound.Tasks(outbound.Loops{
		Chain:            "bitcoin",
		BroadcastTimeout: LeaseDuration,
		PollInterval:     config.PollInterval,
		ProcessNext:      w.ProcessNext, Settle: w.SettleNext,
	})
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

// TaskNames is what this lane actually schedules, derived from Tasks.
func (w *Worker) TaskNames(config TaskConfig) []string {
	return outbound.TaskNames(w.Tasks(config))
}
