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

// Node is the network boundary one withdrawal cycle needs.
type Node interface {
	AccountState(ctx context.Context, address string) (AccountState, error)
	// NetworkReserve and TrustLine serve issued-currency payments only; they are
	// on the one interface so a node that cannot answer them fails to compile
	// into this lane rather than at the first IOU withdrawal.
	NetworkReserve(ctx context.Context) (NetworkReserve, error)
	TrustLine(ctx context.Context, address, currency, issuer string) (TrustLine, error)
	Submit(ctx context.Context, blob string) (SendOutcome, string, error)
}

// WorkerConfig bounds one worker; every relationship is validated at construction.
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

// ProcessNext claims one withdrawal, signs it, and sends it.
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

	// One call, so the sequence and the validated ledger describe one moment.
	account, err := w.node.AccountState(ctx, w.signer.Address())
	if err != nil {
		return errors.Join(
			fmt.Errorf("read the XRPL account state: %w", err),
			w.release(ctx, execution.Lease, "account_state_unavailable"))
	}

	// Refresh the refusal evidence from the chain this cycle: a stale
	// "provisioned" line the issuer has since frozen burns the fee.
	if err := w.observeIssued(ctx, *execution, account); err != nil {
		return errors.Join(err, w.release(ctx, execution.Lease, "trust_line_unavailable"))
	}

	prepared, err := w.store.PrepareSignedTransaction(ctx, execution.Lease, w.signer,
		SigningRequest{
			Account: account, LedgerWindow: w.config.LedgerWindow,
			FeeDrops: w.config.FeeDrops, ProviderID: w.config.ProviderID,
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
	_, err = w.store.Broadcast(ctx, prepared, w.config.RetryDelay, w.node.Submit)
	return err
}

// observeIssued refreshes the durable evidence an issued-currency refusal is
// made against: the source account's reserve position and both ends' trust
// lines. No-op for native: XRP needs no line, and protect_xrpl_trust_line
// refuses a row for a native asset. The reserve is recorded because the fee is
// XRP even when the payment is not.
func (w *Worker) observeIssued(
	ctx context.Context, execution Execution, account AccountState,
) error {
	if !execution.IsIssued() {
		return nil
	}
	reserve, err := w.node.NetworkReserve(ctx)
	if err != nil {
		return fmt.Errorf("read the XRPL network reserve: %w", err)
	}
	if err := w.store.RecordReserve(ctx, ReserveObservation{
		BlockchainID: execution.Lease.BlockchainID, Address: execution.SourceAddress,
		BalanceDrops: account.BalanceDrops, OwnerCount: account.OwnerCount,
		BaseDrops: reserve.BaseDrops, IncrementDrops: reserve.IncrementDrops,
		ObservedLedger: account.ValidatedLedger,
	}); err != nil {
		return err
	}
	for _, address := range []string{execution.SourceAddress, execution.DestinationAddress} {
		line, err := w.node.TrustLine(
			ctx, address, execution.IssuedCurrency, execution.IssuedIssuer)
		if err != nil {
			return fmt.Errorf("read the XRPL trust line of %s: %w", address, err)
		}
		if !line.Present {
			// A zero-limit, zero-balance row, not a skipped write: "no line" must
			// overwrite a row that says there is one. xrpl_trust_line_refusal
			// reads that pair as not provisioned, the same as no row.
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

// release returns a claim to the queue; Claim only matches `queued`.
func (w *Worker) release(ctx context.Context, lease Lease, code string) error {
	if err := w.store.ReleaseClaim(ctx, lease, w.config.RetryDelay, code); err != nil {
		return fmt.Errorf("release the claim after %s: %w", code, err)
	}
	return nil
}
