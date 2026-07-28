package solanaoutbound

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
)

// fakeNode answers only what recovery asks, and records the slot it was asked
// about — which is the wiring under test.
type fakeNode struct {
	height     uint64
	heightAt   map[uint64]uint64
	askedSlots []uint64
	// rentErr is what the destination-account preflight answers. Nil keeps the
	// recovery-only refusal below.
	rentErr error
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

func (n *fakeNode) DestinationAccountRent(context.Context, string, string) (int64, error) {
	if n.rentErr != nil {
		return 0, n.rentErr
	}
	return 0, errors.New("recovery must not price a token account")
}

// TestRecoveryMeasuresItsHorizonAtTheScannersOwnSlot.
//
// The cluster's head height is not the horizon and never was. What the worker
// has to establish is how far INGESTION has read, and the only honest way to say
// that in block heights is to take the scanner's own slot watermark from the
// database and ask the node what height that slot holds. A worker that reported
// the cluster head instead would requeue a withdrawal the scanner has not caught
// up to yet, and this chain pays that twice.
func TestRecoveryMeasuresItsHorizonAtTheScannersOwnSlot(t *testing.T) {
	f := newFixture(t)
	f.held(t, 100_000, 100_100)

	node := &fakeNode{height: 100_101, heightAt: map[uint64]uint64{watermarkSlot: 100_000}}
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

	// The scanner catches up; nothing else changes.
	node.heightAt[watermarkSlot] = 100_100
	if err := worker.RecoverExpired(context.Background()); err != nil {
		t.Fatalf("recovery cycle after ingestion caught up: %v", err)
	}
	if got := f.status(t); got != "queued" {
		t.Fatalf("withdrawal is %s after ingestion passed the horizon, want queued", got)
	}
}

// TestARecoveryCycleAdoptsALandedTransaction proves the loop asks the definitive
// question first: a transaction that is on chain never waits for a timeout.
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
