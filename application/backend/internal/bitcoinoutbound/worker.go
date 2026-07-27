package bitcoinoutbound

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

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

// ProcessNext claims one withdrawal, signs it, and sends it. It returns nil when
// there is nothing to do.
//
// Unlike the Tron and EVM lanes there is no companion recovery loop. A rejected
// or unknown send requeues the withdrawal directly, because on Bitcoin retrying
// is safe unconditionally: the retry spends the same outpoints, and the chain
// permits at most one transaction spending them to confirm.
func (w *Worker) ProcessNext(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidWorker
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
