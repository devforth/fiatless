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

type SweepSettings struct {
	Enabled bool `env:"BITCOIN_SWEEP_ENABLED, default=false"`

	MinimumSweepSat int64 `env:"BITCOIN_SWEEP_MINIMUM_SAT, default=100000"`

	PollInterval time.Duration `env:"BITCOIN_SWEEP_POLL_INTERVAL, default=30s"`
}

const (
	sweepOwner             = "fiatless-bitcoin-sweep"
	sweepLeaseDuration     = 120 * time.Second
	sweepCoinLeaseDuration = 600 * time.Second
	sweepRetryDelay        = 60 * time.Second
	// Slow on purpose: sweeping more often than deposits arrive wastes fees.
	sweepOpenInterval     = 15 * time.Minute
	sweepBroadcastTimeout = 45 * time.Second
)

func (settings SweepSettings) SweepWorkerConfig(networkID uuid.UUID) WorkerConfig {
	return WorkerConfig{
		Owner: sweepOwner, NetworkIDs: []uuid.UUID{networkID},
		LeaseDuration: sweepLeaseDuration, CoinLeaseDuration: sweepCoinLeaseDuration,
		RetryDelay: sweepRetryDelay, ProviderID: providerID,
	}
}

// Link and settle are separate loops: linking runs on detection, settlement only after the coins are marked spent.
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

func (w *Worker) OpenSweep(
	ctx context.Context, network SweepNetwork, settings SweepSettings,
) error {
	if w == nil || ctx == nil {
		return ErrInvalidWorker
	}
	_, err := w.store.OpenSweep(ctx, network, w.config.Owner)
	if errors.Is(err, ErrNoSweepWork) ||
		errors.Is(err, bitcoinutxo.ErrNothingToConsolidate) {
		return nil
	}
	return err
}

// A refused send leaves the run `signing` with its coins held; ClaimSweep retakes it after the lease.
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
		// Neither took a reservation, so the claim can go straight back.
		if errors.Is(err, bitcoinutxo.ErrNothingToConsolidate) ||
			errors.Is(err, bitcoinutxo.ErrNotWorthSweeping) {
			return w.releaseSweep(ctx, *run, "nothing_worth_sweeping", SweepWaited)
		}
		return errors.Join(err, w.releaseSweep(ctx, *run, "signing_failed", SweepAttempted))
	}

	// The outcome is written whatever it is: only a recorded send can be re-sent.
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
	// A run that already holds coins cannot return to the queue; it waits out its lease.
	if errors.Is(err, ErrSweepConflict) && run.ReservationID != nil {
		return nil
	}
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
