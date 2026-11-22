package solanaoutbound

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

type fakeNode struct {
	rentErr error
}

func (n *fakeNode) Treasury(context.Context, string) (TreasuryBalance, error) {
	return fundedTreasury, nil
}

// Funded, as its treasury is.
func (n *fakeNode) TokenBalance(context.Context, string, string) (uint64, error) {
	return 1_000_000_000_000, nil
}

func (n *fakeNode) Send(context.Context, string) (SendOutcome, string, error) {
	return SendAmbiguous, "", errors.New("recovery must not send")
}

func (n *fakeNode) Simulate(context.Context, []byte) (any, error) {
	return nil, errors.New("recovery must not run a payout")
}

func (n *fakeNode) DestinationAccountRent(context.Context, string, string) (int64, bool, error) {
	if n.rentErr != nil {
		return 0, false, n.rentErr
	}
	return 0, false, errors.New("recovery must not price a token account")
}

func (n *fakeNode) DestinationOwner(context.Context, string) error { return nil }

// The horizon is the height our own scanner stored, never a node's figure; the block one past the expiry still counts.
func TestRecoveryMeasuresItsHorizonAtTheScannersOwnBlock(t *testing.T) {
	f := newFixture(t)
	f.held(t, 100_000, 100_100)

	worker, err := NewWorker(f.store, &fakeNode{}, f.signer, WorkerConfig{
		Owner: "recovery", NetworkIDs: []uuid.UUID{f.blockchainID},
		LeaseDuration: time.Minute, FeeLamports: 5000,
		RetryDelay: time.Second, ProviderID: "solana-rpc",
	})
	if err != nil {
		t.Fatalf("build the worker: %v", err)
	}
	for _, height := range []uint64{100_000, 100_100, pastExpiry - 1} {
		f.recordIngestedHeight(t, height)
		if err := worker.RecoverExpired(context.Background()); err != nil {
			t.Fatalf("recovery cycle at height %d: %v", height, err)
		}
		if got := f.status(t); got != "signing" {
			t.Fatalf("withdrawal is %s with the scanner at height %d, want signing until it reads %d", got, height,
				pastExpiry)
		}
	}

	f.recordIngestedHeight(t, pastExpiry)
	if err := worker.RecoverExpired(context.Background()); err != nil {
		t.Fatalf("recovery cycle after ingestion caught up: %v", err)
	}
	if got := f.status(t); got != "queued" {
		t.Fatalf("withdrawal is %s after ingestion passed the horizon, want queued", got)
	}
}

func TestARecoveryCycleAdoptsALandedTransaction(t *testing.T) {
	f := newFixture(t)
	prepared := f.held(t, 100_000, 100_100)
	f.observeInclusion(t, prepared.TxHash, prepared.FeeLamports)

	worker, err := NewWorker(f.store, &fakeNode{}, f.signer, WorkerConfig{
		Owner: "recovery", NetworkIDs: []uuid.UUID{f.blockchainID},
		LeaseDuration: time.Minute, FeeLamports: 5000,
		RetryDelay: time.Second, ProviderID: "solana-rpc",
	})
	if err != nil {
		t.Fatalf("build the worker: %v", err)
	}
	if err := worker.RecoverExpired(context.Background()); err != nil {
		t.Fatalf("recovery cycle: %v", err)
	}
	if got := f.status(t); got != "broadcast" {
		t.Fatalf("withdrawal is %s, want adopted into broadcast", got)
	}
}
