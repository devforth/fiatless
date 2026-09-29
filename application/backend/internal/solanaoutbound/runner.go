package solanaoutbound

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	chainsolana "fiatless/internal/chainsync/solana"
	"fiatless/internal/outbound"

	"github.com/google/uuid"
)

type Node interface {
	Treasury(ctx context.Context, address string) (TreasuryBalance, error)
	TokenBalance(ctx context.Context, owner, mint string) (uint64, error)
	Window(ctx context.Context) (BlockhashWindow, error)
	BlockHeight(ctx context.Context) (uint64, error)
	BlockHeightAt(ctx context.Context, slot uint64) (uint64, error)
	Send(ctx context.Context, encoded string) (SendOutcome, string, error)
	DestinationAccountRent(ctx context.Context, owner, mint string) (int64, error)
}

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

func (w *Worker) ProcessNext(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidWorker
	}
	due, err := w.store.hasDueWithdrawal(ctx, w.config.NetworkIDs)
	if err != nil || !due {
		return err
	}
	// Before the claim, so the gate holds back what these balances cannot fund.
	treasury, err := w.node.Treasury(ctx, w.signer.Address())
	if err != nil {
		// Unclaimed: a claim spends an attempt, and an unanswered read is not a delivery.
		return err
	}
	if treasury.Tokens, err = w.treasuryTokens(ctx); err != nil {
		return err
	}
	execution, err := w.store.claimFundable(ctx, w.config.Owner, w.config.NetworkIDs,
		w.config.LeaseDuration, treasury, w.config.FeeLamports)
	if errors.Is(err, ErrNoWork) {
		return w.store.markHeldBack(ctx, w.config.NetworkIDs, treasury, w.config.FeeLamports)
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
			read := fmt.Errorf("read the Solana destination token account: %w", err)
			// Unusable is an answer and spends the attempt; unknown is back-pressure and does not.
			if errors.Is(err, ErrDestinationAccountUnusable) {
				return errors.Join(read, w.release(ctx, execution.Lease, "destination_token_account_unusable"))
			}
			return errors.Join(read, w.deferClaim(ctx, execution.Lease, "destination_token_account_unknown"))
		}
	}

	window, err := w.node.Window(ctx)
	if err != nil {
		return errors.Join(
			fmt.Errorf("read a Solana blockhash window: %w", err),
			w.deferClaim(ctx, execution.Lease, "blockhash_unavailable"))
	}

	prepared, err := w.store.PrepareSignedTransaction(ctx, execution.Lease, w.signer,
		SigningRequest{
			Window: window, FeeLamports: w.config.FeeLamports,
			ProviderID:                     w.config.ProviderID,
			DestinationAccountRentLamports: rent,
			Treasury:                       &treasury,
		})
	if err != nil {
		if outbound.IsInsufficientBalance(err) {
			// A precondition, not a delivery: fail now rather than retry to the same answer.
			return w.store.FailUnsignedClaim(ctx, execution.Lease,
				"insufficient_balance", "insufficient confirmed balance for withdrawal")
		}
		code := "signing_failed"
		switch {
		case errors.Is(err, ErrTreasuryRentFloor):
			code = treasuryHeldBackCode
		case errors.Is(err, ErrTreasuryTokensShort):
			code = fundsHeldBackCode
		case errors.Is(err, outbound.ErrAccountFrozen):
			code = outbound.AccountFrozenCode
		}
		return errors.Join(err, w.release(ctx, execution.Lease, code))
	}
	_, err = w.store.Broadcast(ctx, prepared, w.node.Send)
	return err
}

// The treasury's account for every mint a due payout sends; a mint that will not parse stays unread, so held back.
func (w *Worker) treasuryTokens(ctx context.Context) (map[uuid.UUID]uint64, error) {
	due, err := w.store.dueSPLAssets(ctx, w.config.NetworkIDs)
	if err != nil {
		return nil, err
	}
	tokens := make(map[uuid.UUID]uint64, len(due))
	for _, asset := range due {
		mint, err := chainsolana.NormalizeAddress(asset.Mint)
		if err != nil {
			continue
		}
		balance, err := w.node.TokenBalance(ctx, w.signer.Address(), mint)
		if err != nil {
			return nil, fmt.Errorf("read the Solana treasury's %s balance: %w", mint, err)
		}
		tokens[asset.ChainAssetID] = balance
	}
	return tokens, nil
}

// A claim whose worker died before signing has no intent, so nothing below would find it.
func (w *Worker) RecoverExpired(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidWorker
	}
	return errors.Join(w.store.lane.RequeueStrandedClaims(ctx, w.config.NetworkIDs), w.recoverSigned(ctx))
}

// Adoption runs first: a landed transaction is resolved by its hash, never by a timeout.
func (w *Worker) recoverSigned(ctx context.Context) error {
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
		// No usable watermark yet.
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

// Slot first, then the node's height at that slot; the other order can overstate the horizon.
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

// At once: recovery requeues an unsigned claim only once its lease has expired.
func (w *Worker) release(ctx context.Context, lease Lease, code string) error {
	if err := w.store.ReleaseClaim(ctx, lease, w.config.RetryDelay, code); err != nil {
		return fmt.Errorf("release the claim after %s: %w", code, err)
	}
	return nil
}

// Back-pressure: the node did not answer, so the claim goes back with its attempt refunded.
func (w *Worker) deferClaim(ctx context.Context, lease Lease, code string) error {
	if err := w.store.lane.DeferUnsignedClaim(ctx, lease, w.config.RetryDelay, code); err != nil {
		return fmt.Errorf("defer the claim after %s: %w", code, err)
	}
	return nil
}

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

// Refuses once an intent exists: a re-sign could take a fresh blockhash while the first is still includable.
func (s *Store) ReleaseClaim(
	ctx context.Context, lease Lease, retryDelay time.Duration, code string,
) error {
	if s == nil || s.lane == nil {
		return ErrInvalidStore
	}
	err := s.lane.ReleaseUnsignedClaim(ctx, lease, retryDelay, code)
	if errors.Is(err, outbound.ErrClaimSigned) {
		return ErrStillLive
	}
	return err
}
