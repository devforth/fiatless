package xrploutbound

import (
	"context"
	"errors"
	"time"

	"fiatless/internal/outbound"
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
	RecoveryPollInterval   time.Duration `env:"XRPL_OUTBOUND_RECOVERY_POLL_INTERVAL, default=30s"`
	SettlementPollInterval time.Duration `env:"XRPL_OUTBOUND_SETTLEMENT_POLL_INTERVAL, default=10s"`
	BroadcastTimeout       time.Duration `env:"XRPL_OUTBOUND_BROADCAST_TIMEOUT, default=30s"`
}

// Tasks returns the three durable loops: sign-and-send, recovery, and settlement.
//
// # What the recovery loop is for, given XRPL has a nonce
//
// The sequence makes a RE-SIGN safe: two transactions bearing it are mutually
// exclusive, so a rejected send requeues inside Broadcast with nothing to undo.
// What the sequence cannot do is tell this process which of the two happened
// when the node never answered — and a re-sign then carries a NEW sequence,
// which is a second includable transaction. So an ambiguous send parks, and this
// loop is what frees it, on the absence proof rather than on a timer.
//
// The same loop owns every other state no other loop can leave: a claim that
// died before it signed, a signing that died before it submitted, and a
// transaction that reached the chain while the process that sent it was gone.
// One loop, because they share one question — what does the ingested chain say
// about the hashes this withdrawal signed — and three loops asking it separately
// would answer it three ways.
func (w *Worker) Tasks(config TaskConfig) []tasks.Task {
	if w == nil {
		return nil
	}
	return outbound.Tasks(outbound.Loops{
		Chain:              "xrpl",
		BroadcastTimeout:   config.LeaseDuration + config.BroadcastTimeout,
		BroadcastInterval:  config.BroadcastPollInterval,
		RecoveryInterval:   config.RecoveryPollInterval,
		SettlementInterval: config.SettlementPollInterval,
		ProcessNext:        w.ProcessNext, Recover: w.Recover, Settle: w.SettleNext,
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
