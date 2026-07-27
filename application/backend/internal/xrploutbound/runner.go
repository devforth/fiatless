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

// release returns a claim to the queue. Claim only matches `queued`, so without
// this every signing failure would strand the withdrawal permanently.
func (w *Worker) release(ctx context.Context, lease Lease, code string) error {
	if err := w.store.ReleaseClaim(ctx, lease, w.config.RetryDelay, code); err != nil {
		return fmt.Errorf("release the claim after %s: %w", code, err)
	}
	return nil
}
