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

// Node is the network boundary one withdrawal cycle needs. It is deliberately
// small: everything else about the send is already decided and signed.
type Node interface {
	// SendRaw sends exact signed bytes. It must report accepted only when a node
	// acknowledged the transaction — including when the node says it already had
	// it — and must never report rejected for an outcome it could not establish.
	SendRaw(ctx context.Context, wire []byte) (SendOutcome, string, error)
}

// FeeSource supplies the rate a signing prices against.
type FeeSource interface {
	FeeRate(ctx context.Context) (int64, error)
}

// WorkerConfig bounds one worker. Every value is validated at construction, so a
// misconfigured deployment fails at startup rather than mid-withdrawal.
type WorkerConfig struct {
	Owner      string
	NetworkIDs []uuid.UUID
	// LeaseDuration must outlive one signing and send cycle.
	LeaseDuration time.Duration
	// CoinLeaseDuration is how long a UTXO hold survives without progress. It is
	// NOT an expiry for the signed transaction: nothing expires on Bitcoin, and
	// migration 42 refuses to release a signed reservation regardless.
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
	signer Signer
	config WorkerConfig
}

var ErrInvalidWorker = errors.New("invalid Bitcoin outbound worker")

func NewWorker(
	store *Store, node Node, fees FeeSource, signer Signer, config WorkerConfig,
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
	// A coin hold that outlived its withdrawal lease could be reclaimed by
	// another worker while this one is still signing against it.
	if config.CoinLeaseDuration < config.LeaseDuration {
		return nil, fmt.Errorf(
			"%w: coin lease must be at least the withdrawal lease", ErrInvalidWorker)
	}
	return &Worker{store: store, node: node, fees: fees, signer: signer, config: config}, nil
}

// ProcessNext does one unit of outbound work: it follows a transaction that
// reached the chain, finishes a send a dead worker left in the air, fences one
// that can never finish, or else claims a withdrawal, signs it and sends it. It
// returns nil when there is nothing to do.
//
// The first three go before the claim because they are the states with money in
// them, and none of them is reachable from the claim: it matches `queued` with
// attempts remaining and no open case, which is exactly what those rows are not.
func (w *Worker) ProcessNext(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidWorker
	}
	// Adoption goes before recovery, and both go before the claim.
	//
	// Adoption is a read of evidence already ingested, and it ENDS the case: the
	// transaction is on chain, so re-sending it would at best be wasted traffic
	// and at worst a node answering "already in block chain" as an error, which
	// requeues the row for another lap. Recovery then handles the narrower state
	// where nothing landed and the bytes may still be in the air.
	//
	// Neither failure may become the lane's failure. Returning here would let ONE
	// unrecoverable stranded row stop every other withdrawal from being claimed —
	// a blast radius strictly worse than the strand these exist to fix. The row
	// stays stranded and is retried next cycle; the log is how an operator learns
	// it is stuck.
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

	// Fencing runs BEFORE the claim, and does not short-circuit it.
	//
	// Before: a withdrawal whose coins are gone is still `queued` and still
	// claimable, so every cycle burns an attempt and a signing lease to reach the
	// same refusal. Fencing it first stops that on the first pass rather than
	// after max_attempts of it, and Claim skips a fenced row from then on.
	//
	// Not short-circuiting: fencing completes no work. Returning here would let
	// one stuck row idle the whole lane.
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

	// The rate is read BEFORE signing and refused rather than defaulted. A
	// deployment with no estimate must not send at a guessed rate: too low and
	// the transaction sits unconfirmable while its coins stay held.
	//
	// From here on every failure path must release the claim. Claim moved this
	// withdrawal to `signing` in its own transaction, and Claim only ever matches
	// `queued` — so a failure that simply returns leaves it in a state no worker
	// can pick up again, permanently.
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
		// Insufficient funds is a wait, not a fault: the treasury may be mid-
		// consolidation, or another reservation may be holding the window. It
		// still has to release the claim — swallowing it to nil while the
		// withdrawal sat in `signing` was a silent no-op that no amount of
		// waiting would recover from.
		if errors.Is(err, bitcoinutxo.ErrInsufficientFunds) {
			return releaseErr
		}
		return errors.Join(err, releaseErr)
	}

	_, err = w.store.Broadcast(ctx, prepared, w.config.RetryDelay, w.node.SendRaw)
	return err
}

// release returns a claim to the queue, recording why. A failure to release is
// reported alongside the original error rather than replacing it: the original
// says what went wrong, and this says whether the withdrawal is stuck.
func (w *Worker) release(ctx context.Context, lease Lease, code safeErrorCode) error {
	if err := w.store.ReleaseClaim(ctx, lease, w.config.RetryDelay, code); err != nil {
		return fmt.Errorf("release the claim after %s: %w", code, err)
	}
	return nil
}
