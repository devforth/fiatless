package bitcoinoutbound

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"fiatless/internal/applog"
	"fiatless/internal/bitcoinutxo"
	"fiatless/internal/outbound"
	"fiatless/pkg/blockchains/bitcoin/txsize"

	"github.com/google/uuid"
)

type Node interface {
	// Never reports rejected for an outcome it could not establish.
	SendRaw(ctx context.Context, wire []byte) (SendOutcome, string, error)
}

type FeeSource interface {
	FeeRate(ctx context.Context) (int64, error)
}

type WorkerConfig struct {
	Owner             string
	NetworkIDs        []uuid.UUID
	LeaseDuration     time.Duration
	CoinLeaseDuration time.Duration
	RetryDelay        time.Duration
	ProviderID        string
}

type Worker struct {
	store  *Store
	node   Node
	fees   FeeSource
	signer *TreasurySigner
	config WorkerConfig
	// What one treasury coin adds to a payout's size; the gate prices coins with it.
	inputVBytes int64
	// A change output back to the treasury, and the least change that is not dust.
	changeVBytes, changeDust int64
}

var ErrInvalidWorker = errors.New("invalid Bitcoin outbound worker")

func NewWorker(
	store *Store, node Node, fees FeeSource, signer *TreasurySigner, config WorkerConfig,
) (*Worker, error) {
	if store == nil || node == nil || fees == nil || signer == nil {
		return nil, ErrInvalidWorker
	}
	config.Owner = strings.TrimSpace(config.Owner)
	config.ProviderID = strings.TrimSpace(config.ProviderID)
	if config.Owner == "" || len(config.Owner) > 255 || config.ProviderID == "" ||
		len(config.NetworkIDs) == 0 || config.LeaseDuration <= 0 ||
		config.CoinLeaseDuration <= 0 || config.RetryDelay < 0 {
		return nil, ErrInvalidWorker
	}
	// A coin hold shorter than the lease could be reclaimed mid-signing.
	if config.CoinLeaseDuration < config.LeaseDuration {
		return nil, fmt.Errorf(
			"%w: coin lease must be at least the withdrawal lease", ErrInvalidWorker)
	}
	treasuryScript, err := signer.ScriptFor(signer.TreasuryAddress())
	if err != nil {
		return nil, fmt.Errorf("%w: treasury script: %v", ErrInvalidWorker, err)
	}
	return &Worker{
		store: store, node: node, fees: fees, signer: signer, config: config,
		inputVBytes:  int64(txsize.InputVBytes(treasuryScript)),
		changeVBytes: int64(txsize.OutputVBytes(treasuryScript)), changeDust: txsize.DustLimit(treasuryScript),
	}, nil
}

// Adopt, recover and fence first: those rows hold money the claim cannot reach.
func (w *Worker) ProcessNext(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidWorker
	}
	// Adoption before recovery: a landed transaction ends the case. Neither failure may stop the lane.
	if _, err := w.store.AdoptLandedTransaction(ctx, w.config.NetworkIDs); err == nil {
		return nil
	} else if !errors.Is(err, ErrNothingLanded) {
		applog.L().Error("bitcoin landed-transaction adoption failed; continuing",
			"error", err)
	}
	if _, err := w.store.RecoverStrandedSend(
		ctx, w.config.NetworkIDs, w.config.RetryDelay, w.node.SendRaw,
	); err == nil {
		return nil
	} else if !errors.Is(err, ErrNoWork) {
		applog.L().Error("bitcoin stranded-send recovery failed; continuing to claim",
			"error", err)
	}

	// Fence before the claim so a dead withdrawal stops burning attempts; fencing completes no work, so no early return.
	if _, err := w.store.ParkUnresolvableSigning(
		ctx, w.config.NetworkIDs, w.config.Owner,
	); err != nil && !errors.Is(err, ErrNothingToPark) {
		applog.L().Error("bitcoin operator fencing failed; continuing", "error", err)
	}

	due, err := w.store.hasDueWork(ctx, w.config.NetworkIDs)
	if err != nil || !due {
		return err
	}
	// Before the claim, so the gate prices this cycle's fee; an unanswered read is not a delivery.
	feeRate, err := w.fees.FeeRate(ctx)
	if err != nil {
		return fmt.Errorf("read the Bitcoin fee rate: %w", err)
	}
	gate := feeGate{rate: feeRate, inputVBytes: w.inputVBytes}
	execution, err := w.store.claimFundable(
		ctx, w.config.Owner, w.config.NetworkIDs, w.config.LeaseDuration, gate)
	if errors.Is(err, ErrNoWork) {
		return w.store.markHeldBack(ctx, w.config.NetworkIDs, gate)
	}
	if err != nil {
		return err
	}

	// From here on every failure path must release the claim, or the withdrawal stays in `signing` forever.
	prepared, err := w.store.PrepareSignedTransaction(ctx, execution.Lease, w.signer,
		SigningRequest{
			FeeRateSatPerVByte: feeRate,
			CoinLeaseDuration:  w.config.CoinLeaseDuration,
			ProviderID:         w.config.ProviderID,
		})
	if err != nil {
		if outbound.IsInsufficientBalance(err) {
			// A precondition, not a delivery: fail now rather than retry to the same answer.
			return w.store.FailUnsignedClaim(ctx, execution.Lease,
				"insufficient_balance", "insufficient confirmed balance for withdrawal")
		}
		code := CodeSigningFailed
		switch {
		case errors.Is(err, bitcoinutxo.ErrInsufficientFunds):
			code = CodeTreasuryFundsInsufficient
		case errors.Is(err, outbound.ErrAccountFrozen):
			code = CodeAccountFrozen
		}
		releaseErr := w.release(ctx, execution.Lease, code)
		// Insufficient funds is a wait, not a fault, but the claim is still released.
		if errors.Is(err, bitcoinutxo.ErrInsufficientFunds) {
			return releaseErr
		}
		return errors.Join(err, releaseErr)
	}

	_, err = w.store.Broadcast(ctx, prepared, w.config.RetryDelay, w.node.SendRaw)
	return err
}

func (w *Worker) release(ctx context.Context, lease Lease, code safeErrorCode) error {
	if err := w.store.ReleaseClaim(ctx, lease, w.config.RetryDelay, code); err != nil {
		return fmt.Errorf("release the claim after %s: %w", code, err)
	}
	return nil
}
