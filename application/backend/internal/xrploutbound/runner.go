package xrploutbound

import (
	"context"
	"errors"
	"fiatless/internal/outbound"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

type Node interface {
	AccountState(ctx context.Context, address string) (AccountState, error)
	NetworkReserve(ctx context.Context) (NetworkReserve, error)
	TrustLine(ctx context.Context, address, currency, issuer string) (TrustLine, error)
	Submit(ctx context.Context, blob string) (SendOutcome, string, error)
}

type WorkerConfig struct {
	Owner         string
	NetworkIDs    []uuid.UUID
	LeaseDuration time.Duration
	LedgerWindow  uint32
	FeeDrops      int64
	RetryDelay    time.Duration
	ProviderID    string
}

type Worker struct {
	store  *Store
	node   Node
	signer Signer
	config WorkerConfig
}

var ErrInvalidWorker = errors.New("invalid XRPL outbound worker")

func NewWorker(store *Store, node Node, signer Signer, config WorkerConfig) (*Worker, error) {
	if store == nil || node == nil || signer == nil {
		return nil, ErrInvalidWorker
	}
	config.Owner = strings.TrimSpace(config.Owner)
	config.ProviderID = strings.TrimSpace(config.ProviderID)
	if config.Owner == "" || len(config.Owner) > 255 || config.ProviderID == "" ||
		len(config.NetworkIDs) == 0 || config.LeaseDuration <= 0 ||
		config.RetryDelay < 0 || config.FeeDrops <= 0 {
		return nil, ErrInvalidWorker
	}
	if config.LedgerWindow == 0 || config.LedgerWindow > maxLedgerWindow {
		return nil, fmt.Errorf("%w: ledger window must be between 1 and %d",
			ErrInvalidWorker, maxLedgerWindow)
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
	// Before the claim, so the reserve gate reads this cycle's balance; signing reuses it.
	account, observeErr := w.observeReserve(ctx)
	var execution *Execution
	if observeErr != nil {
		// Ungated: the release below spends the attempt, so a treasury the node cannot read never wedges the queue.
		execution, err = w.store.Claim(
			ctx, w.config.Owner, w.config.NetworkIDs, w.config.LeaseDuration)
	} else {
		execution, err = w.store.claimFundable(
			ctx, w.config.Owner, w.config.NetworkIDs, w.config.LeaseDuration, w.config.FeeDrops)
	}
	if errors.Is(err, ErrNoWork) {
		if observeErr != nil {
			return nil
		}
		return w.store.markReserveHeldBack(ctx, w.config.NetworkIDs, w.config.FeeDrops)
	}
	if err != nil {
		return err
	}
	if observeErr != nil {
		return errors.Join(
			fmt.Errorf("read the XRPL account state: %w", observeErr),
			w.release(ctx, execution.Lease, "account_state_unavailable"))
	}

	// Refresh every cycle: a stale line the issuer has since frozen burns the fee.
	if err := w.observeIssued(ctx, *execution); err != nil {
		return errors.Join(err, w.release(ctx, execution.Lease, "trust_line_unavailable"))
	}

	prepared, err := w.store.PrepareSignedTransaction(ctx, execution.Lease, w.signer,
		SigningRequest{
			Account: account, LedgerWindow: w.config.LedgerWindow,
			FeeDrops: w.config.FeeDrops, ProviderID: w.config.ProviderID,
		})
	if err != nil {
		if outbound.IsInsufficientBalance(err) {
			// A precondition, not a delivery: fail now rather than retry to the same answer.
			return w.store.FailUnsignedClaim(ctx, execution.Lease,
				"insufficient_balance", "insufficient confirmed balance for withdrawal")
		}
		code := "signing_failed"
		if errors.Is(err, ErrReserveUnmet) {
			code = reserveHeldBackCode
		}
		return errors.Join(err, w.release(ctx, execution.Lease, code))
	}
	_, err = w.store.Broadcast(ctx, prepared, w.config.RetryDelay, w.node.Submit)
	return err
}

// Recorded for native payouts too: the reserve gate and the fence both read it.
func (w *Worker) observeReserve(ctx context.Context) (AccountState, error) {
	account, err := w.node.AccountState(ctx, w.signer.Address())
	if err != nil {
		return AccountState{}, err
	}
	reserve, err := w.node.NetworkReserve(ctx)
	if err != nil {
		return AccountState{}, fmt.Errorf("read the XRPL network reserve: %w", err)
	}
	for _, networkID := range w.config.NetworkIDs {
		if err := w.store.RecordReserve(ctx, ReserveObservation{
			BlockchainID: networkID, Address: w.signer.Address(),
			BalanceDrops: account.BalanceDrops, OwnerCount: account.OwnerCount,
			BaseDrops: reserve.BaseDrops, IncrementDrops: reserve.IncrementDrops,
			ObservedLedger: account.ValidatedLedger,
		}); err != nil {
			return AccountState{}, err
		}
	}
	return account, nil
}

func (w *Worker) observeIssued(ctx context.Context, execution Execution) error {
	if !execution.IsIssued() {
		return nil
	}
	for _, address := range []string{execution.SourceAddress, execution.DestinationAddress} {
		line, err := w.node.TrustLine(
			ctx, address, execution.IssuedCurrency, execution.IssuedIssuer)
		if err != nil {
			return fmt.Errorf("read the XRPL trust line of %s: %w", address, err)
		}
		if !line.Present {
			// Written as zero, not skipped: "no line" must overwrite a row that says there is one.
			line.Limit, line.Balance = "0", "0"
		}
		if err := w.store.RecordTrustLine(ctx, TrustLineObservation{
			BlockchainID: execution.Lease.BlockchainID, Address: address,
			ChainAssetID: execution.Lease.ChainAssetID,
			Limit:        line.Limit, Balance: line.Balance,
			Frozen: line.Frozen, PeerFrozen: line.PeerFrozen,
			Authorized: line.Authorized, ObservedLedger: line.ObservedLedger,
		}); err != nil {
			return err
		}
	}
	return nil
}

func (w *Worker) release(ctx context.Context, lease Lease, code string) error {
	if err := w.store.ReleaseClaim(ctx, lease, w.config.RetryDelay, code); err != nil {
		return fmt.Errorf("release the claim after %s: %w", code, err)
	}
	return nil
}
