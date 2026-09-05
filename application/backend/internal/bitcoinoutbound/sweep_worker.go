package bitcoinoutbound

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"fiatless/internal/applog"
	"fiatless/internal/bitcoinutxo"
	"fiatless/internal/tasks"
)

// SweepSettings are the deployment-owned part of the consolidation lane: the
// switch, the threshold and one cadence. They live beside the withdrawal
// worker's config rather than in their own worker because the two share a
// signer, a node and a fee source, and duplicating those is how a deployment
// ends up sweeping under one fee policy and withdrawing under another. The
// lease, the coin hold and the retry delay are the worker's own bounds
// (SweepWorkerConfig).
type SweepSettings struct {
	Enabled bool `env:"BITCOIN_SWEEP_ENABLED, default=false"`

	// MinimumSweepSat is what must reach the treasury for a sweep to be worth
	// its fee. Below it the lane waits rather than failing: more coins arrive,
	// or the fee rate falls, and both happen without intervention.
	MinimumSweepSat int64 `env:"BITCOIN_SWEEP_MINIMUM_SAT, default=100000"`

	// PollInterval paces execution, linking and settlement. Opening a
	// consolidation runs on its own, deliberately slow, cadence (sweepOpenInterval).
	PollInterval time.Duration `env:"BITCOIN_SWEEP_POLL_INTERVAL, default=30s"`
}

const (
	sweepOwner             = "fiatless-bitcoin-sweep"
	sweepLeaseDuration     = 120 * time.Second
	sweepCoinLeaseDuration = 600 * time.Second
	sweepRetryDelay        = 60 * time.Second
	// sweepOpenInterval is how often the lane considers starting a
	// consolidation. Deliberately slow: sweeping more often than deposits arrive
	// just pays more fees to move the same coins.
	sweepOpenInterval     = 15 * time.Minute
	sweepBroadcastTimeout = 45 * time.Second
)

// SweepWorkerConfig is the consolidation worker's bounds, projected here so
// the lane's constants and the worker cannot drift apart at the call site.
func (settings SweepSettings) SweepWorkerConfig(networkID uuid.UUID) WorkerConfig {
	return WorkerConfig{
		Owner: sweepOwner, NetworkIDs: []uuid.UUID{networkID},
		LeaseDuration: sweepLeaseDuration, CoinLeaseDuration: sweepCoinLeaseDuration,
		RetryDelay: sweepRetryDelay, ProviderID: providerID,
	}
}

// SweepTasks returns the consolidation lane's four loops.
//
// # Why link and settlement are separate loops
//
// They wait on different things and would otherwise block each other. Linking
// must happen while the transaction is merely DETECTED — the confirmation worker
// materialises effects once and a link written after that is useless — whereas
// settlement cannot finish until the ingester has marked the coins spent, which
// is several blocks later. One loop doing both would either link too late or
// spin on a settlement that cannot yet succeed.
func (w *Worker) SweepTasks(network SweepNetwork, settings SweepSettings) []tasks.Task {
	if w == nil || !settings.Enabled {
		return nil
	}
	open := sweepOpenInterval
	poll := settings.PollInterval
	return []tasks.Task{
		{
			Name: "canonical-bitcoin-sweep-open", Timeout: time.Minute, CycleDelay: &open,
			Do: func(ctx context.Context) error { return w.OpenSweep(ctx, network, settings) },
		},
		{
			Name:       "canonical-bitcoin-sweep-execute",
			Timeout:    w.config.LeaseDuration + sweepBroadcastTimeout,
			CycleDelay: &poll,
			Do:         func(ctx context.Context) error { return w.SweepNext(ctx, settings) },
		},
		{
			Name: "canonical-bitcoin-sweep-link", Timeout: time.Minute, CycleDelay: &poll,
			Do: func(ctx context.Context) error { return w.LinkSweeps(ctx, settings) },
		},
		{
			Name: "canonical-bitcoin-sweep-settlement", Timeout: time.Minute, CycleDelay: &poll,
			Do: func(ctx context.Context) error { return w.SettleSweeps(ctx, settings) },
		},
	}
}

// SweepTaskNames is what the consolidation lane actually schedules, derived
// from SweepTasks for the reason given on Worker.TaskNames.
func (w *Worker) SweepTaskNames(
	network SweepNetwork, settings SweepSettings,
) []string {
	scheduled := w.SweepTasks(network, settings)
	names := make([]string, 0, len(scheduled))
	for _, task := range scheduled {
		names = append(names, task.Name)
	}
	return names
}

// OpenSweep queues a consolidation when none is in flight.
func (w *Worker) OpenSweep(
	ctx context.Context, network SweepNetwork, settings SweepSettings,
) error {
	if w == nil || ctx == nil {
		return ErrInvalidWorker
	}
	_, err := w.store.OpenSweep(ctx, network, w.config.Owner)
	// A run already in flight, and no deposit coins to sweep, are both the
	// ordinary outcome of a loop on a timer rather than faults.
	if errors.Is(err, ErrNoSweepWork) ||
		errors.Is(err, bitcoinutxo.ErrNothingToConsolidate) {
		return nil
	}
	return err
}

// SweepNext finishes a send left in the air, or else claims a consolidation,
// signs it and sends it.
//
// # Why a refused send does not requeue here the way a withdrawal does
//
// It requeues in exactly the same way, and for the same reason — the retry
// spends the same outpoints, so the chain permits at most one of them to
// confirm. The difference is only that the run stays in `signing` with its coins
// held, because migration 47 forbids a queued run from naming a reservation.
// ClaimSweep picks it up again once the lease lapses.
//
// # Why adoption and recovery run here rather than in loops of their own
//
// Both are one query, and both find nothing on almost every cycle. Paying for a
// lane, a lease and a poll interval to learn that twice over would cost more
// than it saves — and the withdrawal lane already folds the same two steps into
// ProcessNext for the same reason.
func (w *Worker) SweepNext(ctx context.Context, settings SweepSettings) error {
	if w == nil || ctx == nil {
		return ErrInvalidWorker
	}
	// Adoption first: the transaction is already on chain, so re-sending it is at
	// best wasted traffic, and a re-signing is not merely wasteful but refused —
	// the coins are consumed. Neither failure may become the lane's failure; the
	// run stays where it is and the log is how an operator learns it is stuck.
	if _, err := w.store.AdoptLandedSweep(ctx, w.config.NetworkIDs); err == nil {
		return nil
	} else if !errors.Is(err, ErrNoSweepLanded) {
		applog.L().Error("bitcoin consolidation adoption failed; continuing",
			"error", err)
	}
	if _, err := w.store.RecoverStrandedSweepSend(
		ctx, w.config.NetworkIDs, w.node.SendRaw,
	); err == nil {
		return nil
	} else if !errors.Is(err, ErrNoSweepWork) {
		applog.L().Error("bitcoin consolidation stranded-send recovery failed; continuing",
			"error", err)
	}

	run, err := w.store.ClaimSweep(ctx, w.config.Owner, w.config.NetworkIDs, w.config.LeaseDuration)
	if errors.Is(err, ErrNoSweepWork) {
		return nil
	}
	if err != nil {
		return err
	}

	feeRate, err := w.fees.FeeRate(ctx)
	if err != nil {
		return errors.Join(
			fmt.Errorf("price the Bitcoin consolidation: %w", err),
			w.releaseSweep(ctx, *run, "fee_rate_unavailable", SweepWaited))
	}

	prepared, err := w.store.PrepareSweep(ctx, *run, w.signer, feeRate, SweepPolicy{
		MinimumSweepSat:   settings.MinimumSweepSat,
		CoinLeaseDuration: w.config.CoinLeaseDuration,
		ProviderID:        w.config.ProviderID,
	})
	if err != nil {
		// Nothing to sweep and not worth sweeping are both ordinary waits, and
		// neither has taken a reservation — so the claim goes straight back.
		if errors.Is(err, bitcoinutxo.ErrNothingToConsolidate) ||
			errors.Is(err, bitcoinutxo.ErrNotWorthSweeping) {
			return w.releaseSweep(ctx, *run, "nothing_worth_sweeping", SweepWaited)
		}
		return errors.Join(err, w.releaseSweep(ctx, *run, "signing_failed", SweepAttempted))
	}

	// The outcome is written whatever it is. Reporting a refusal without
	// recording it was the send-before-state gap: nothing durable then
	// distinguished "signed but never offered to a node" from "offered, and we
	// never learned the answer", and only the second can be finished by a
	// re-send.
	outcome, err := w.store.SendSweep(ctx, prepared, w.node.SendRaw)
	if err != nil {
		return err
	}
	if outcome != SendAccepted {
		return fmt.Errorf("%w: Bitcoin consolidation %s was not accepted (%s)",
			ErrSweepNotSent, prepared.TxID, outcome)
	}
	return nil
}

// ErrSweepNotSent means a consolidation's bytes were offered to a node that did
// not accept them. The run keeps its coins and stays in `signing`, which is the
// safe state: those bytes may still be propagating.
var ErrSweepNotSent = errors.New("Bitcoin consolidation was not accepted")

// LinkSweeps attributes one broadcast consolidation's addresses.
func (w *Worker) LinkSweeps(ctx context.Context, settings SweepSettings) error {
	if w == nil || ctx == nil {
		return ErrInvalidWorker
	}
	err := w.store.LinkSweepTransaction(ctx, w.config.Owner, w.config.NetworkIDs)
	if errors.Is(err, ErrSweepNotSettled) {
		return nil
	}
	return err
}

// SettleSweeps retires one consolidation whose coins the chain has taken.
func (w *Worker) SettleSweeps(ctx context.Context, settings SweepSettings) error {
	if w == nil || ctx == nil {
		return ErrInvalidWorker
	}
	err := w.store.SettleSweep(ctx, w.config.Owner, w.config.NetworkIDs)
	if errors.Is(err, ErrSweepNotSettled) {
		return nil
	}
	return err
}

func (w *Worker) releaseSweep(
	ctx context.Context, run SweepRun,
	code string, release SweepRelease,
) error {
	err := w.store.ReleaseSweepClaim(ctx, run, w.config.RetryDelay, code, release)
	// A run that already holds coins cannot return to the queue — the schema
	// forbids it, because queued means "has not selected yet". It waits out its
	// lease instead, still bound to the same outpoints.
	if errors.Is(err, ErrSweepConflict) && run.ReservationID != nil {
		return nil
	}
	if err != nil {
		return fmt.Errorf("release the sweep claim after %s: %w", code, err)
	}
	return nil
}

// SweepNetworkFor builds the network descriptor a sweep runs against. The
// project is not a parameter: it is read from the coins at open time.
func SweepNetworkFor(
	blockchainID, chainAssetID uuid.UUID, treasuryAddress string,
) SweepNetwork {
	return SweepNetwork{
		BlockchainID: blockchainID, ChainAssetID: chainAssetID,
		TreasuryAddress: treasuryAddress,
	}
}
