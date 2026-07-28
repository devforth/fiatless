package xrploutbound

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Node is the network boundary one withdrawal cycle needs.
type Node interface {
	AccountState(ctx context.Context, address string) (AccountState, error)
	// NetworkReserve and TrustLine are what an issued-currency payment needs and
	// a native one does not. They are on the one interface rather than an
	// optional second so a node that cannot answer them fails to COMPILE into
	// this lane, instead of failing at 3am the first time somebody withdraws an
	// IOU through a node adapter nobody extended.
	NetworkReserve(ctx context.Context) (NetworkReserve, error)
	TrustLine(ctx context.Context, address, currency, issuer string) (TrustLine, error)
	Submit(ctx context.Context, blob string) (SendOutcome, string, error)
}

// WorkerConfig bounds one worker. Every relationship is validated at
// construction so a misconfigured deployment fails at startup.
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

	// The sequence and the validated ledger come from ONE call, so they cannot
	// describe different moments — a sequence read separately from the ledger it
	// was current in would produce a window anchored to the wrong point.
	account, err := w.node.AccountState(ctx, w.signer.Address())
	if err != nil {
		return errors.Join(
			fmt.Errorf("read the XRPL account state: %w", err),
			w.release(ctx, execution.Lease, "account_state_unavailable"))
	}

	// Refresh the evidence the refusals are made against, from the chain, in this
	// cycle. A stale trust line is worse than none: it says "provisioned" about
	// a line the issuer froze an hour ago, and the payment burns its fee.
	if err := w.observeIssued(ctx, *execution, account); err != nil {
		return errors.Join(err, w.release(ctx, execution.Lease, "trust_line_unavailable"))
	}

	prepared, err := w.store.PrepareSignedTransaction(ctx, execution.Lease, w.signer,
		SigningRequest{
			Account: account, LedgerWindow: w.config.LedgerWindow,
			FeeDrops: w.config.FeeDrops, ProviderID: w.config.ProviderID,
		})
	if err != nil {
		return errors.Join(err, w.release(ctx, execution.Lease, "signing_failed"))
	}
	_, err = w.store.Broadcast(ctx, prepared, w.config.RetryDelay, w.node.Submit)
	return err
}

// observeIssued refreshes the durable evidence an issued-currency refusal is
// made against: the source account's reserve position, and both ends' trust
// lines.
//
// It is a no-op for a native withdrawal. XRP needs no line, and observing one
// would write a row for an asset migration 93 refuses to hold.
//
// # Why the reserve is recorded even though the check below is about a trust line
//
// The fee is XRP. An account can hold a full, unfrozen, authorized IOU balance
// and still be unable to move any of it, because everything it has is inside its
// own reserve. That is a completely different operator fix — send the account
// XRP — from anything the trust line can tell them.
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
			// A zero-limit, zero-balance row, NOT a skipped write. "The node says
			// there is no line" has to overwrite a row that says there is one, or
			// a line the issuer closed since the last observation would keep
			// vouching for a payment that will now fail. migration 93 reads that
			// pair as 'trust_line_is_not_provisioned', the same as no row.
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

// release returns a claim to the queue. Claim only matches `queued`, so without
// this every signing failure would strand the withdrawal permanently.
func (w *Worker) release(ctx context.Context, lease Lease, code string) error {
	if err := w.store.ReleaseClaim(ctx, lease, w.config.RetryDelay, code); err != nil {
		return fmt.Errorf("release the claim after %s: %w", code, err)
	}
	return nil
}
