package evmsweep

import (
	"context"
	"math/big"
	"sync/atomic"
	"testing"
	"time"

	"fiatless/internal/sweeps"
	"fiatless/internal/tasks"
	"fiatless/internal/tronoutbound"
)

// Counts the network reference reads; answers for another network once wrong is set.
type identityCountingTronNode struct {
	stubTronNode
	references atomic.Int64
	wrong      atomic.Bool
}

func (n *identityCountingTronNode) NetworkReference(ctx context.Context) (string, error) {
	n.references.Add(1)
	if n.wrong.Load() {
		return "0x0badbeef", nil
	}
	return n.stubTronNode.NetworkReference(ctx)
}

// The fixture's worker over node instead of its stub.
func (f *tronSweepFixture) workerOver(t *testing.T, node TronSweepRPC) *TronSweepWorker {
	t.Helper()
	observation, err := NewTronObservationNetwork(f.blockchainID, tronSweepFixtureReference, "tron-sweep-grpc", node)
	if err != nil {
		t.Fatal(err)
	}
	planning, err := NewTronPlanningNetwork(f.blockchainID, tronSweepFixtureReference, "tron-sweep-grpc", node,
		TronFeePolicyDigest())
	if err != nil {
		t.Fatal(err)
	}
	worker, err := NewTronSweepWorker(f.store, f.executions, observation, planning, f.broadcaster,
		TronSweepWorkerConfig{
			Owner: tronSweepFixtureOwner, LeaseDuration: 2 * time.Minute, PlanningPageSize: 50,
			NodeTimeout: 20 * time.Second, BroadcastTimeout: 15 * time.Second,
		})
	if err != nil {
		t.Fatal(err)
	}
	return worker
}

// R28-SCALE-POLICY-RELEASE: reservation asks the network's identity once a burst, not before every balance read, which
// halved its pace at a given round trip. A burst ends at a failed run, so a node now on another network is asked again
// by the next burst and refused there.
func TestReservationAsksTheNetworksIdentityOnceABurst(t *testing.T) {
	f := newTronSweepFixture(t)
	f.seedTronWallets(t, 1, 120)
	node := &identityCountingTronNode{stubTronNode: stubTronNode{
		reference: tronSweepFixtureReference, balance: big.NewInt(20_000_000),
		prices:         TronFeePrices{BandwidthPerByte: 1000, EnergyPerUnit: 420},
		referenceBlock: tronoutbound.ReferenceBlock{Number: 1, ID: make([]byte, 32)},
	}}
	worker := f.workerOver(t, node)
	ctx := context.Background()
	if err := worker.QueueSessions(ctx); err != nil {
		t.Fatal(err)
	}
	if err := worker.PlanNext(ctx); err != nil {
		t.Fatal(err)
	}
	queued := func() int64 {
		return f.scalar(t, `SELECT count(*) FROM evm_sweep_items WHERE blockchain_id = ? AND status = 'queued'`,
			f.blockchainID)
	}
	// A 1 s tick: a 250 ms burst of 13 runs.
	fakeBurstClock(t, 10*time.Millisecond)
	reserve := pacedTask(t, worker.Tasks(TronSweepTaskConfig{PollInterval: 3 * time.Second}), "reserve")
	before := queued()
	runTick(reserve)
	if took := before - queued(); took < 3 || node.references.Load() != 1 {
		t.Fatalf("one burst took %d items and read the network's identity %d times, want several items and one read",
			took, node.references.Load())
	}
	runTick(reserve)
	if got := node.references.Load(); got != 2 {
		t.Fatalf("the next burst read the identity %d times in all, want it asked again once", got)
	}

	node.wrong.Store(true)
	before = queued()
	runTick(reserve)
	if took, got := before-queued(), node.references.Load(); took != 0 || got != 3 {
		t.Fatalf("against a node on another network a burst took %d items after %d identity reads, want none after 3",
			took, got)
	}
}

// A leg that signs reads the network's identity on its own run, even inside a burst whose reservation already did.
func TestALegThatSignsReadsTheNetworksIdentityItself(t *testing.T) {
	t.Parallel()
	f := newTronSweepFixture(t)
	f.sweepToReservation(t)
	node := &identityCountingTronNode{stubTronNode: stubTronNode{
		reference: tronSweepFixtureReference, balance: big.NewInt(20_000_000),
		prices:         TronFeePrices{BandwidthPerByte: 1000, EnergyPerUnit: 420},
		referenceBlock: tronoutbound.ReferenceBlock{Number: 1, ID: make([]byte, 32)},
	}}
	worker := f.workerOver(t, node)
	// The burst's reservation saw the network answer as itself, then the leg signs in the same burst.
	run := tasks.Burst(tasks.Task{Do: func(ctx context.Context) error {
		if err := sweeps.OnceABurst(sweeps.IdentifyOncePerBurst(ctx), f.blockchainID, func() error { return nil }); err != nil {
			return err
		}
		return worker.ProcessNext(ctx)
	}}, 0)
	if err := run.Do(context.Background()); err != nil {
		t.Fatalf("broadcast the leg: %v", err)
	}
	if got := node.references.Load(); got == 0 {
		t.Fatal("a leg signed without reading the network's identity")
	}
}
