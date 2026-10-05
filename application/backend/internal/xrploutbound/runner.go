package xrploutbound

import (
	"context"
	"errors"
	"fiatless/internal/applog"
	"fiatless/internal/outbound"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

type Node interface {
	ReserveReader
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
	needed, err := w.store.needsTreasuryRead(ctx, w.config.NetworkIDs, w.signer.Address(), true)
	if err != nil || !needed {
		return err
	}
	// Before the claim, so the gate reads this cycle's balances; signing reuses them.
	account, err := observeReserve(ctx, w.store, w.node, w.signer.Address(), w.config.NetworkIDs)
	// Never funded, it holds nothing: a payout waits for funds, unless the ledger cannot cover it anyway.
	unfunded := errors.Is(err, ErrAccountNotFound)
	if err != nil && !unfunded {
		// Unclaimed: a claim spends an attempt, and an unanswered read is not a delivery.
		return fmt.Errorf("read the XRPL treasury: %w", err)
	}
	if !unfunded {
		read, err := observeIssuedCustody(ctx, w.store, w.node, w.signer.Address(), w.config.NetworkIDs)
		if err != nil {
			// Custody alone: it holds back no payout.
			applog.L().Warn("XRPL treasury custody read failed; payouts continue", "error", err)
		}
		if err := w.observeTreasuryLines(ctx, read); err != nil {
			return err
		}
	}
	execution, err := w.store.claimFundable(ctx, w.config.Owner, w.config.NetworkIDs,
		w.config.LeaseDuration, w.config.FeeDrops, unfunded)
	if errors.Is(err, ErrNoWork) {
		return w.store.markHeldBack(ctx, w.config.NetworkIDs, w.config.FeeDrops, unfunded)
	}
	if err != nil {
		return err
	}

	// Refresh every cycle: a stale line the issuer has since frozen burns the fee. An unfunded account has none.
	if !unfunded {
		if err := w.observeIssued(ctx, *execution); err != nil {
			// No account holds no line: an answer, so it spends the attempt; a read that failed is back-pressure.
			if errors.Is(err, ErrAccountNotFound) {
				return errors.Join(err, w.release(ctx, execution.Lease, "trust_line_account_not_found"))
			}
			return errors.Join(err, w.deferClaim(ctx, execution.Lease, "trust_line_unavailable"))
		}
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
		var refused treasuryLineRefused
		if errors.As(err, &refused) {
			return w.store.FailUnsignedClaim(ctx, execution.Lease, string(refused), refused.Error())
		}
		code := "signing_failed"
		switch {
		case errors.Is(err, ErrReserveUnmet):
			code = reserveHeldBackCode
		case errors.Is(err, ErrIssuedFundsUnmet):
			code = fundsHeldBackCode
		case errors.Is(err, outbound.ErrAccountFrozen):
			code = outbound.AccountFrozenCode
		}
		return errors.Join(err, w.release(ctx, execution.Lease, code))
	}
	_, err = w.store.Broadcast(ctx, prepared, w.config.RetryDelay, w.node.Submit)
	return err
}

// The treasury's own line for every due issued payout, for the gate, unless custody read it; the issuer has none.
func (w *Worker) observeTreasuryLines(ctx context.Context, read map[uuid.UUID]bool) error {
	due, err := w.store.dueIssuedAssets(ctx, w.config.NetworkIDs)
	if err != nil {
		return err
	}
	for _, asset := range due {
		if asset.Issuer == w.signer.Address() || read[asset.ChainAssetID] {
			continue
		}
		if _, err := observeLine(ctx, w.store, w.node, asset.BlockchainID, asset.ChainAssetID,
			w.signer.Address(), asset.Currency, asset.Issuer); err != nil {
			return err
		}
	}
	return nil
}

func (w *Worker) observeIssued(ctx context.Context, execution Execution) error {
	if !execution.IsIssued() {
		return nil
	}
	for _, address := range []string{execution.SourceAddress, execution.DestinationAddress} {
		if _, err := observeLine(ctx, w.store, w.node, execution.Lease.BlockchainID, execution.Lease.ChainAssetID,
			address, execution.IssuedCurrency, execution.IssuedIssuer); err != nil {
			return err
		}
	}
	return nil
}

func observeLine(
	ctx context.Context, store *Store, node ReserveReader, blockchainID, chainAssetID uuid.UUID,
	address, currency, issuer string,
) (TrustLine, error) {
	line, err := node.TrustLine(ctx, address, currency, issuer)
	if err != nil {
		return TrustLine{}, fmt.Errorf("read the XRPL trust line of %s: %w", address, err)
	}
	if !line.Present {
		// Written as zero, not skipped: "no line" must overwrite a row that says there is one.
		line.Limit, line.Balance = "0", "0"
	}
	return line, store.RecordTrustLine(ctx, TrustLineObservation{
		BlockchainID: blockchainID, Address: address, ChainAssetID: chainAssetID,
		Limit: line.Limit, Balance: line.Balance,
		Frozen: line.Frozen, PeerFrozen: line.PeerFrozen,
		Authorized: line.Authorized, ObservedLedger: line.ObservedLedger,
		IssuerGlobalFreeze: line.IssuerGlobalFreeze, IssuerTransferRate: line.IssuerTransferRate,
	})
}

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
