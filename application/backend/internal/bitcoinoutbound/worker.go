package bitcoinoutbound

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"fiatless/internal/applog"
	"fiatless/internal/bitcoinutxo"

	"github.com/google/uuid"
)

// Node is the network boundary one withdrawal cycle needs.
type Node interface {
	// SendRaw sends exact signed bytes. It reports accepted only when a node
	// acknowledged the transaction (including "already had it"), and never
	// rejected for an outcome it could not establish.
	SendRaw(ctx context.Context, wire []byte) (SendOutcome, string, error)
}

// FeeSource supplies the rate a signing prices against.
type FeeSource interface {
	FeeRate(ctx context.Context) (int64, error)
}

// WorkerConfig bounds one worker; every value is validated at construction.
type WorkerConfig struct {
	Owner      string
	NetworkIDs []uuid.UUID
	// LeaseDuration must outlive one signing and send cycle.
	LeaseDuration time.Duration
	// CoinLeaseDuration is the UTXO hold; not an expiry, nothing expires on Bitcoin.
	CoinLeaseDuration time.Duration
	// RetryDelay defers the next claim after a rejected or unknown send.
	RetryDelay time.Duration
	ProviderID string
}

// Worker runs one Bitcoin withdrawal per invocation.
type Worker struct {
	store  *Store
	node   Node
	fees   FeeSource
	signer *TreasurySigner
	config WorkerConfig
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
	return &Worker{store: store, node: node, fees: fees, signer: signer, config: config}, nil
}

// ProcessNext does one unit of outbound work: adopt a landed transaction,
// finish a stranded send, fence an unfinishable one, or else claim, sign and
// send; nil when idle. The first three hold money the claim cannot reach.
func (w *Worker) ProcessNext(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidWorker
	}
	// Adoption before recovery: a landed transaction ends the case. Neither
	// failure may stop the lane; the log is how an operator learns a row is stuck.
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

	// Fencing before the claim stops a dead withdrawal burning an attempt every
	// cycle; it does not short-circuit, because fencing completes no work.
	if _, err := w.store.ParkUnresolvableSigning(
		ctx, w.config.NetworkIDs, w.config.Owner,
	); err != nil && !errors.Is(err, ErrNothingToPark) {
		applog.L().Error("bitcoin operator fencing failed; continuing", "error", err)
	}

	execution, err := w.store.Claim(
		ctx, w.config.Owner, w.config.NetworkIDs, w.config.LeaseDuration)
	if errors.Is(err, ErrNoWork) {
		return nil
	}
	if err != nil {
		return err
	}

	// A guessed rate can strand held coins. From here on every failure path must
	// release the claim, or the withdrawal stays in `signing` permanently.
	feeRate, err := w.fees.FeeRate(ctx)
	if err != nil {
		return errors.Join(
			fmt.Errorf("read the Bitcoin fee rate: %w", err),
			w.release(ctx, execution.Lease, CodeFeeEstimateUnavailable))
	}

	prepared, err := w.store.PrepareSignedTransaction(ctx, execution.Lease, w.signer,
		SigningRequest{
			FeeRateSatPerVByte: feeRate,
			CoinLeaseDuration:  w.config.CoinLeaseDuration,
			ProviderID:         w.config.ProviderID,
		})
	if err != nil {
		code := CodeSigningFailed
		if errors.Is(err, bitcoinutxo.ErrInsufficientFunds) {
			code = CodeInsufficientFunds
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

// release returns a claim to the queue, recording why.
func (w *Worker) release(ctx context.Context, lease Lease, code safeErrorCode) error {
	if err := w.store.ReleaseClaim(ctx, lease, w.config.RetryDelay, code); err != nil {
		return fmt.Errorf("release the claim after %s: %w", code, err)
	}
	return nil
}
