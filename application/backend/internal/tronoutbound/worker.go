package tronoutbound

import (
	"context"
	"errors"
	"fiatless/internal/outbound"
	"fmt"
	"math/big"
	"strings"
	"time"

	api "fiatless/pkg/proto/tron/api"

	"github.com/google/uuid"
)

// Node is the network boundary one withdrawal cycle needs.
type Node interface {
	// NowBlock supplies the reference block a signing commits to.
	NowBlock(context.Context) (*api.BlockExtention, error)
	// BroadcastRaw sends exact signed bytes: accepted only when a node
	// acknowledged, and an error rather than a rejection when the outcome is unknown.
	BroadcastRaw(ctx context.Context, wire []byte) (accepted bool, reference string, err error)
}

// WorkerConfig bounds one worker; every value is validated at construction.
type WorkerConfig struct {
	Owner      string
	NetworkIDs []uuid.UUID
	// LeaseDuration must outlive one signing and send cycle.
	LeaseDuration time.Duration
	// ExpirationWindow is how long a signed transaction may remain includable.
	ExpirationWindow time.Duration
	// MaximumFeeSun is held against the project's native balance for one send.
	MaximumFeeSun *big.Int
	// FeeLimitSun caps energy on a TRC-20 call.
	FeeLimitSun int64
	// RetryDelay defers the next claim after a proven non-send.
	RetryDelay time.Duration
	ProviderID string
}

// Worker runs one Tron withdrawal per invocation.
type Worker struct {
	store  *Store
	node   Node
	signer Signer
	config WorkerConfig
}

var ErrInvalidWorker = errors.New("invalid Tron outbound worker")

func NewWorker(store *Store, node Node, signer Signer, config WorkerConfig) (*Worker, error) {
	if store == nil || node == nil || signer == nil {
		return nil, ErrInvalidWorker
	}
	config.Owner = strings.TrimSpace(config.Owner)
	config.ProviderID = strings.TrimSpace(config.ProviderID)
	if config.Owner == "" || len(config.Owner) > 255 || config.ProviderID == "" ||
		len(config.NetworkIDs) == 0 || config.LeaseDuration <= 0 ||
		config.RetryDelay < 0 || config.FeeLimitSun < 0 ||
		config.MaximumFeeSun == nil || config.MaximumFeeSun.Sign() <= 0 {
		return nil, ErrInvalidWorker
	}
	if config.ExpirationWindow <= 0 || config.ExpirationWindow > maxExpirationWindow {
		return nil, fmt.Errorf(
			"%w: expiration window must be positive and at most %s",
			ErrInvalidWorker, maxExpirationWindow)
	}
	// A transaction outliving its lease could be re-signed by another worker
	// while still includable.
	if config.ExpirationWindow >= config.LeaseDuration {
		return nil, fmt.Errorf(
			"%w: expiration window must be shorter than the lease duration",
			ErrInvalidWorker)
	}
	return &Worker{store: store, node: node, signer: signer, config: config}, nil
}

// ProcessNext claims one withdrawal, signs it, and sends it; nil when there is
// nothing to do. An unknown send outcome is left for the expiry proof, which
// decides it with evidence.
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

	// Until the intent is written every failure must give the claim back: only
	// Broadcast, adoption or the expiry proof leave `signing`, and the last two
	// need an intent to find.
	block, err := w.node.NowBlock(ctx)
	if err != nil {
		return errors.Join(
			fmt.Errorf("read Tron reference block: %w", err),
			w.release(ctx, execution.Lease, "reference_block_unavailable"))
	}
	reference, err := ReferenceBlockOf(block)
	if err != nil {
		return errors.Join(err,
			w.release(ctx, execution.Lease, "reference_block_unavailable"))
	}

	request := SigningRequest{
		Reference: reference, ExpirationAfter: w.config.ExpirationWindow,
		MaximumFeeSun: new(big.Int).Set(w.config.MaximumFeeSun),
		FeeLimitSun:   w.config.FeeLimitSun, ProviderID: w.config.ProviderID,
	}
	prepared, err := w.store.PrepareSignedTransaction(
		ctx, execution.Lease, w.signer, request)
	if err != nil {
		if outbound.IsInsufficientBalance(err) {
			// A precondition, not a delivery: fail it by name on this attempt
			// rather than spend the other nine reaching the same answer.
			return w.store.FailUnsignedClaim(ctx, execution.Lease,
				"insufficient_balance", "insufficient confirmed balance for withdrawal")
		}
		return errors.Join(err, w.release(ctx, execution.Lease, "signing_failed"))
	}

	_, err = w.store.Broadcast(ctx, prepared,
		func(sendCtx context.Context, wire []byte) (SendOutcome, string, error) {
			accepted, providerReference, sendErr := w.node.BroadcastRaw(sendCtx, wire)
			if sendErr != nil {
				// Unknown, not failed: a rejection here would admit a second signing.
				return SendAmbiguous, providerReference, sendErr
			}
			if accepted {
				return SendAccepted, providerReference, nil
			}
			return SendRejected, providerReference, nil
		})
	return err
}

// release returns a claim to the queue. RecoverExpired cannot: both its
// endings start from tron_transaction_intents, and a claim that failed before
// an intent was written has no row there, while Claim and the reaper match
// only `queued`.
func (w *Worker) release(ctx context.Context, lease Lease, code string) error {
	if err := w.store.ReleaseClaim(ctx, lease, w.config.RetryDelay, code); err != nil {
		return fmt.Errorf("release the claim after %s: %w", code, err)
	}
	return nil
}

// RecoverExpired resolves one withdrawal left in signing by a send whose
// outcome was never learned: the signed hash is on chain and is adopted, or
// the window closed with the hash absent and the holds are released. Adoption
// runs first because frozen money is the worse mistake. Both endings read
// what the scanner recorded, so ErrStillLive means neither is provable yet,
// not a fault.
func (w *Worker) RecoverExpired(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidWorker
	}
	if _, err := w.store.AdoptLandedTransaction(ctx, w.config.NetworkIDs); err != nil &&
		!errors.Is(err, ErrNothingLanded) {
		return err
	}
	_, err := w.store.RecoverNext(
		ctx, w.config.Owner, w.config.NetworkIDs, w.config.RetryDelay)
	if errors.Is(err, ErrStillLive) {
		return nil
	}
	return err
}

// ReferenceBlockOf validates a node block into the reference a signature
// commits to. Exported because the sweep lane
// (internal/evmsweep/tron_signing.go) needs the identical validation.
func ReferenceBlockOf(block *api.BlockExtention) (ReferenceBlock, error) {
	if block == nil || block.BlockHeader == nil ||
		block.BlockHeader.RawData == nil || len(block.Blockid) != 32 {
		return ReferenceBlock{}, errors.New("Tron reference block is incomplete")
	}
	if block.BlockHeader.RawData.Number < 0 {
		return ReferenceBlock{}, errors.New("Tron reference block number is negative")
	}
	return ReferenceBlock{
		Number: block.BlockHeader.RawData.Number,
		ID:     append([]byte(nil), block.Blockid...),
	}, nil
}
