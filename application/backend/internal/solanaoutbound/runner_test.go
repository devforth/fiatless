package solanaoutbound

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
)

type fakeNode struct {
	height     uint64
	heightAt   map[uint64]uint64
	askedSlots []uint64
	rentErr    error
}

func (n *fakeNode) Treasury(context.Context, string) (TreasuryBalance, error) {
	return fundedTreasury, nil
}

// Funded, as its treasury is.
func (n *fakeNode) TokenBalance(context.Context, string, string) (uint64, error) {
	return 1_000_000_000_000, nil
}

func (n *fakeNode) Window(context.Context) (BlockhashWindow, error) {
	return BlockhashWindow{}, errors.New("recovery must not take a blockhash")
}

func (n *fakeNode) BlockHeight(context.Context) (uint64, error) { return n.height, nil }

func (n *fakeNode) BlockHeightAt(_ context.Context, slot uint64) (uint64, error) {
	n.askedSlots = append(n.askedSlots, slot)
	height, ok := n.heightAt[slot]
	if !ok {
		return 0, fmt.Errorf("no block at slot %d", slot)
	}
	return height, nil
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

// The horizon is how far ingestion has read, not the cluster head.
func TestRecoveryMeasuresItsHorizonAtTheScannersOwnSlot(t *testing.T) {
	f := newFixture(t)
	f.held(t, 100_000, 100_100)

	node := &fakeNode{height: 100_101, heightAt: map[uint64]uint64{watermarkSlot: 100_000}}
	f.recordIngestedHeight(t, 100_000)
	worker, err := NewWorker(f.store, node, f.signer, WorkerConfig{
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
	if len(node.askedSlots) != 1 || node.askedSlots[0] != watermarkSlot {
		t.Fatalf("asked the node about slots %v, want exactly the watermark %d",
			node.askedSlots, uint64(watermarkSlot))
	}
	if got := f.status(t); got != "signing" {
		t.Fatalf("withdrawal is %s while ingestion lags, want signing", got)
	}

	node.heightAt[watermarkSlot] = 100_100
	f.recordIngestedHeight(t, 100_100)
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

	node := &fakeNode{height: 100_101, heightAt: map[uint64]uint64{watermarkSlot: 100_100}}
	worker, err := NewWorker(f.store, node, f.signer, WorkerConfig{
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
	if len(node.askedSlots) != 0 {
		t.Fatalf("adoption consulted the node about slots %v; the hash is the answer",
			node.askedSlots)
	}
}
