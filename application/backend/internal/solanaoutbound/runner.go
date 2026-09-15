package solanaoutbound

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"fiatless/internal/outbound"

	"github.com/google/uuid"
)

// Node is the network boundary one withdrawal cycle needs.
type Node interface {
	Window(ctx context.Context) (BlockhashWindow, error)
	BlockHeight(ctx context.Context) (uint64, error)
	BlockHeightAt(ctx context.Context, slot uint64) (uint64, error)
	Send(ctx context.Context, encoded string) (SendOutcome, string, error)
	// DestinationAccountRent is what funding the destination's token account
	// costs, zero when it exists. Only an SPL withdrawal asks.
	DestinationAccountRent(ctx context.Context, owner, mint string) (int64, error)
}

// WorkerConfig bounds one worker.
type WorkerConfig struct {
	Owner         string
	NetworkIDs    []uuid.UUID
	LeaseDuration time.Duration
	FeeLamports   int64
	RetryDelay    time.Duration
	ProviderID    string
}

type Worker struct {
	store  *Store
	node   Node
	signer Signer
	config WorkerConfig
}

var ErrInvalidWorker = errors.New("invalid Solana outbound worker")

func NewWorker(store *Store, node Node, signer Signer, config WorkerConfig) (*Worker, error) {
	if store == nil || node == nil || signer == nil {
		return nil, ErrInvalidWorker
	}
	config.Owner = strings.TrimSpace(config.Owner)
	config.ProviderID = strings.TrimSpace(config.ProviderID)
	if config.Owner == "" || len(config.Owner) > 255 || config.ProviderID == "" ||
		len(config.NetworkIDs) == 0 || config.LeaseDuration <= 0 ||
		config.RetryDelay < 0 || config.FeeLamports <= 0 {
		return nil, ErrInvalidWorker
	}
	return &Worker{store: store, node: node, signer: signer, config: config}, nil
}

// ProcessNext claims one withdrawal, signs it against a fresh blockhash, and
// sends it.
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

	// Asked before the blockhash: the lookup is slow and the blockhash is perishable.
	var rent int64
	if execution.Mint != "" {
		rent, err = w.node.DestinationAccountRent(
			ctx, execution.DestinationAddress, execution.Mint)
		if err != nil {
			// An operator must tell the two apart from the row: the node could
			// not be asked (will pass) versus the account is unusable (will not).
			code := "destination_token_account_unknown"
			if errors.Is(err, ErrDestinationAccountUnusable) {
				code = "destination_token_account_unusable"
			}
			return errors.Join(
				fmt.Errorf("read the Solana destination token account: %w", err),
				w.release(ctx, execution.Lease, code))
		}
	}

	window, err := w.node.Window(ctx)
	if err != nil {
		return errors.Join(
			fmt.Errorf("read a Solana blockhash window: %w", err),
			w.release(ctx, execution.Lease, "blockhash_unavailable"))
	}

	prepared, err := w.store.PrepareSignedTransaction(ctx, execution.Lease, w.signer,
		SigningRequest{
			Window: window, FeeLamports: w.config.FeeLamports,
			ProviderID:                     w.config.ProviderID,
			DestinationAccountRentLamports: rent,
		})
	if err != nil {
		if outbound.IsInsufficientBalance(err) {
			// A precondition, not a delivery: fail it by name on this attempt
			// rather than spend the other nine reaching the same answer.
			return w.store.FailUnsignedClaim(ctx, execution.Lease,
				"insufficient_balance", "insufficient confirmed balance for withdrawal")
		}
		return errors.Join(err, w.release(ctx, execution.Lease, "signing_failed"))
	}
	_, err = w.store.Broadcast(ctx, prepared, w.node.Send)
	return err
}

// RecoverExpired resolves one signed withdrawal that never reached `broadcast`.
// Adoption runs first: a landed transaction is resolved by its own hash and
// never depends on a timeout.
func (w *Worker) RecoverExpired(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidWorker
	}
	err := w.store.AdoptLanded(ctx, w.config.NetworkIDs)
	if err == nil {
		return nil
	}
	if !errors.Is(err, ErrStillLive) {
		return err
	}
	// From the node, never stored: a stale height would call a live transaction dead.
	height, err := w.node.BlockHeight(ctx)
	if err != nil {
		return fmt.Errorf("read the Solana block height: %w", err)
	}
	if height == 0 {
		return errors.New("Solana node reported block height zero")
	}
	ingested, err := w.ingestionHorizon(ctx)
	if errors.Is(err, ErrStillLive) {
		// No usable watermark, so nothing about inclusion is knowable yet.
		return nil
	}
	if err != nil {
		return err
	}
	err = w.store.RecoverExpired(
		ctx, w.config.Owner, w.config.NetworkIDs, height, ingested, w.config.RetryDelay)
	if errors.Is(err, ErrStillLive) {
		return nil
	}
	return err
}

// ingestionHorizon states the scanner's slot watermark as a block height. The
// slot is read first and the node asked about that slot; the other order
// would measure a height the scanner may not have reached.
func (w *Worker) ingestionHorizon(ctx context.Context) (IngestionHorizon, error) {
	slot, err := w.store.IngestedSlot(ctx, w.config.NetworkIDs)
	if err != nil {
		return IngestionHorizon{}, err
	}
	height, err := w.node.BlockHeightAt(ctx, slot)
	if err != nil {
		return IngestionHorizon{}, fmt.Errorf(
			"read the Solana block height at ingested slot %d: %w", slot, err)
	}
	return IngestionHorizon{Slot: slot, BlockHeight: height}, nil
}

// release returns a claim to the queue. RecoverExpired cannot: it joins
// solana_transaction_intents, and a claim that failed before an intent was
// written has no row there, while Claim only matches `queued`.
func (w *Worker) release(ctx context.Context, lease Lease, code string) error {
	if err := w.store.ReleaseClaim(ctx, lease, w.config.RetryDelay, code); err != nil {
		return fmt.Errorf("release the claim after %s: %w", code, err)
	}
	return nil
}

// FailUnsignedClaim closes a claimed withdrawal the project cannot cover; the
// body and the intent refusal are the shared lane's.
func (s *Store) FailUnsignedClaim(ctx context.Context, lease Lease, code, message string) error {
	if s == nil || s.lane == nil {
		return ErrInvalidStore
	}
	err := s.lane.FailUnsignedClaim(ctx, lease, code, message)
	if errors.Is(err, outbound.ErrClaimSigned) {
		return ErrStillLive
	}
	return err
}

// ReleaseClaim returns a claimed withdrawal to the queue after a signing that
// produced no transaction. It refuses while this claim has an intent: a second
// signing could then take a fresh blockhash while the first is still
// includable, and that case belongs to RecoverExpired's proof.
func (s *Store) ReleaseClaim(
	ctx context.Context, lease Lease, retryDelay time.Duration, code string,
) error {
	if s == nil || s.lane == nil {
		return ErrInvalidStore
	}
	if strings.TrimSpace(code) == "" {
		return fmt.Errorf("%w: a safe error code is required", ErrInvalidStore)
	}
	err := s.lane.ReleaseUnsignedClaim(ctx, lease, retryDelay, code)
	if errors.Is(err, outbound.ErrClaimSigned) {
		return ErrStillLive
	}
	return err
}
