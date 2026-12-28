package bitcoinoutbound

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/devforth/fiatless/application/backend/internal/applog"
	"github.com/devforth/fiatless/application/backend/internal/bitcoinutxo"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/tasks"
)

// The lane composes wherever Bitcoin does; the network's Auto sweep row is its on and off.
type SweepSettings struct {
	MinimumSweepSat int64 `env:"BITCOIN_SWEEP_MINIMUM_SAT, default=100000"`

	// Tests only: zero polls every sweepPollInterval.
	PollInterval time.Duration
}

const (
	sweepOwner            = "fiatless-bitcoin-sweep"
	sweepLeaseDuration    = 120 * time.Second
	sweepRetryDelay       = 60 * time.Second
	sweepPollInterval     = 30 * time.Second
	sweepBroadcastTimeout = 45 * time.Second
)

func (settings SweepSettings) SweepWorkerConfig(networkID uuid.UUID) WorkerConfig {
	return WorkerConfig{
		Owner: sweepOwner, NetworkIDs: []uuid.UUID{networkID},
		LeaseDuration: sweepLeaseDuration, RetryDelay: sweepRetryDelay, ProviderID: providerID,
	}
}

// Link and settle are separate loops: linking runs on detection, settlement only after the coins are marked spent.
func (w *Worker) SweepTasks(network SweepNetwork, settings SweepSettings) []tasks.Task {
	if w == nil {
		return nil
	}
	// The open asks every poll, paced by the network's auto sweep interval (SweepIntervalHeld), as the planner is.
	poll := cmp.Or(settings.PollInterval, sweepPollInterval)
	return []tasks.Task{
		{
			Name: "canonical-bitcoin-sweep-open", Timeout: time.Minute, CycleDelay: &poll,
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

// The held payments' runs first, then the scheduled open.
func (w *Worker) OpenSweep(
	ctx context.Context, network SweepNetwork, settings SweepSettings,
) error {
	if w == nil || ctx == nil {
		return ErrInvalidWorker
	}
	return errors.Join(w.store.moveReturns(ctx, network.BlockchainID, w.config.Owner),
		w.openScheduled(ctx, network, settings))
}

// Nothing while a person has the network's auto sweep off.
func (w *Worker) openScheduled(ctx context.Context, network SweepNetwork, settings SweepSettings) error {
	off, err := w.store.AutoSweepOff(ctx, network.BlockchainID)
	if err != nil {
		return err
	}
	w.sweepOff.Store(off)
	if off {
		return nil
	}
	if held, err := w.store.SweepIntervalHeld(ctx, network.BlockchainID); err != nil || held {
		return err
	}
	return w.OpenSweepNow(ctx, network, settings)
}

// A person's Sweep now: one run per network in flight (uq_bitcoin_sweep_runs_in_flight), the scheduled open's or this,
// and only over coins that reach the minimum.
func (w *Worker) OpenSweepNow(ctx context.Context, network SweepNetwork, settings SweepSettings) error {
	if w == nil || ctx == nil {
		return ErrInvalidWorker
	}
	_, err := w.store.OpenSweep(ctx, network, w.config.Owner, settings.MinimumSweepSat)
	if errors.Is(err, ErrNoSweepWork) ||
		errors.Is(err, bitcoinutxo.ErrNothingToConsolidate) {
		return nil
	}
	return err
}

// As the last scheduled open read it.
func (w *Worker) AutoSweepOff() bool { return w != nil && w.sweepOff.Load() }

// A refused or unanswered send leaves the run `signing` with its coins held; it is re-driven once the lease lapses.
func (w *Worker) SweepNext(ctx context.Context, settings SweepSettings) error {
	if w == nil || ctx == nil {
		return ErrInvalidWorker
	}
	// Adoption first: once on chain a re-send is wasted and a re-signing refused.
	if _, err := w.store.AdoptLandedSweep(ctx, w.config.NetworkIDs); err == nil {
		return nil
	} else if !errors.Is(err, ErrNoSweepLanded) {
		applog.L().Error("bitcoin consolidation adoption failed; continuing",
			"error", err)
	}
	if closed, err := w.store.CloseStrandedSweepSends(ctx, w.config.NetworkIDs); err != nil {
		applog.L().Error("bitcoin consolidation stranded-send close failed; continuing",
			"error", err)
	} else if closed > 0 {
		applog.L().Warn("a Bitcoin consolidation send outlived its worker's lease; its outcome is recorded "+
			"unknown and its bytes go out again under a new claim", "attempts", closed)
	}
	if _, err := w.store.RetireUnlandableSweep(
		ctx, w.config.NetworkIDs, w.config.Owner,
	); err == nil {
		return nil
	} else if !errors.Is(err, ErrNoSweepWork) {
		applog.L().Error("bitcoin consolidation retirement failed; continuing",
			"error", err)
	}
	if err := w.resendOffChainSweeps(ctx); err != nil {
		applog.L().Error("sending the reorged Bitcoin consolidations again failed; continuing to claim", "error", err)
	}

	run, err := w.store.ClaimSweep(ctx, w.config.Owner, w.config.NetworkIDs, w.config.LeaseDuration)
	if errors.Is(err, ErrNoSweepWork) {
		return nil
	}
	if err != nil {
		return err
	}
	if run.ReservationID == nil && run.PaymentHoldID == nil {
		retired, err := w.store.RetireSweepBelowMinimum(ctx, *run, settings.MinimumSweepSat)
		if err != nil {
			return errors.Join(err, w.releaseSweep(ctx, *run, "coins_unread", SweepWaited))
		}
		if retired {
			applog.L().Info("a Bitcoin consolidation whose coins no longer reach BITCOIN_SWEEP_MINIMUM_SAT was "+
				"retired as below_sweep_minimum; the next one opens once deposits reach it", "run", run.ID)
			return nil
		}
	}
	policy := SweepPolicy{
		MinimumSweepSat: settings.MinimumSweepSat,
		ProviderID:      w.config.ProviderID,
	}

	if run.ReservationID != nil {
		// Signed bytes need no estimate; without one they simply go out again unchanged.
		feeRate, err := w.fees.FeeRate(ctx)
		if err != nil {
			feeRate = 0
		}
		prepared, err := w.store.RedriveSweep(ctx, *run, w.signer, feeRate, policy)
		if err != nil {
			return err
		}
		return w.sendSweep(ctx, prepared)
	}

	feeRate, err := w.fees.FeeRate(ctx)
	if errors.Is(err, bitcoinutxo.ErrFeeRateOutOfPolicy) {
		// It ends when fees fall, so the lane does not fail.
		if !w.overTheFeeLimit.Swap(true) {
			applog.L().Warn("the node prices Bitcoin consolidations above BITCOIN_OUTBOUND_MAX_FEE_RATE: they wait",
				"network_ids", w.config.NetworkIDs, "error", err, "next_step", "they go out once the estimate "+
					"falls (https://fiatless.devforth.io/operate/alerts/payouts#payoutsoverthefeelimit)")
		}
		return w.releaseSweep(ctx, *run, "fee_rate_unavailable", SweepWaited)
	}
	if err != nil {
		return errors.Join(
			fmt.Errorf("price the Bitcoin consolidation: %w", err),
			w.releaseSweep(ctx, *run, "fee_rate_unavailable", SweepWaited))
	}
	w.overTheFeeLimit.Store(false)

	prepared, err := w.store.PrepareSweep(ctx, *run, w.signer, feeRate, policy)
	if err != nil {
		// None took a reservation, so the claim can go straight back; a held payment's run ends, and its shop is asked.
		nothing := errors.Is(err, bitcoinutxo.ErrNothingToConsolidate)
		notWorth := errors.Is(err, bitcoinutxo.ErrNotWorthSweeping)
		switch {
		case errors.Is(err, ErrReturnWaits):
			return w.releaseSweep(ctx, *run, "held_payment_waits", SweepWaited)
		case run.PaymentHoldID != nil && nothing:
			return failUnsignedSweep(w.store.db.WithContext(ctx), *run, heldCoinsNotAvailable)
		case run.PaymentHoldID != nil && notWorth:
			return failUnsignedSweep(w.store.db.WithContext(ctx), *run, outbound.ReasonAmountBelowFee)
		case nothing || notWorth:
			return w.releaseSweep(ctx, *run, "nothing_worth_sweeping", SweepWaited)
		}
		// A cut is not a failure; a run whose signing committed unseen keeps its reservation, and the release refuses.
		if ctx.Err() != nil {
			return errors.Join(err, w.releaseSweep(ctx, *run, outbound.SigningInterruptedCode, SweepWaited))
		}
		return errors.Join(err, w.releaseSweep(ctx, *run, "signing_failed", SweepAttempted))
	}
	return w.sendSweep(ctx, prepared)
}

// The outcome is written whatever it is: only a recorded send can be re-sent.
func (w *Worker) sendSweep(ctx context.Context, prepared PreparedSweep) error {
	outcome, err := w.store.SendSweep(ctx, prepared, w.node.SendRaw)
	if errors.Is(err, ErrSweepConflict) {
		// Only a replica past this worker's lease closes the attempt or moves the run.
		applog.L().Warn("a Bitcoin consolidation send answered after its worker's lease; another replica "+
			"already took the run over, so this answer is dropped", "run", prepared.RunID, "txid", prepared.TxID)
		return nil
	}
	if err != nil {
		return err
	}
	if outcome != SendAccepted {
		return fmt.Errorf("%w: Bitcoin consolidation %s was not accepted (%s)",
			ErrSweepNotSent, prepared.TxID, outcome)
	}
	return nil
}

var ErrSweepNotSent = errors.New("Bitcoin consolidation was not accepted")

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
	if err != nil {
		return fmt.Errorf("release the sweep claim after %s: %w", code, err)
	}
	return nil
}

func SweepNetworkFor(
	blockchainID, chainAssetID uuid.UUID, treasuryAddress string,
) SweepNetwork {
	return SweepNetwork{
		BlockchainID: blockchainID, ChainAssetID: chainAssetID,
		TreasuryAddress: treasuryAddress,
	}
}
