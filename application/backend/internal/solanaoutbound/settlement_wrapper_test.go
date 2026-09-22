package solanaoutbound

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

// Store.SettleNext is exercised by eight tests in this package. Worker.SettleNext
// -- the wrapper the scheduler actually calls -- was exercised by none.
//
// The wrapper has exactly one job: an empty settlement queue is the ordinary
// state of a lane, not a fault, so it is absorbed; everything else is a fault
// and must reach the scheduler. Get that backwards in the swallowing direction
// and a lane that can no longer settle reports a healthy tick forever.
//
// This lane is the one a copied test would get wrong. Solana's Store.SettleNext
// translates the shared outbound.ErrNothingToSettle into ErrStillLive -- on this
// chain "no settlement work" and "the transaction may yet be included" are the
// same fact -- so ErrStillLive, not ErrNothingToSettle, is what the wrapper has
// to absorb. Asserting the sentinel below is what keeps the two ends together:
// change either one alone and this fails.
func TestSettlementAbsorbsTheIdleOutcomeAndNothingElse(t *testing.T) {
	f := newFixture(t)
	worker, err := NewWorker(f.store, &fakeNode{}, f.signer, WorkerConfig{
		Owner: "solana-settlement", NetworkIDs: []uuid.UUID{f.blockchainID},
		LeaseDuration: time.Minute, FeeLamports: 5000,
		RetryDelay: time.Second, ProviderID: "solana-rpc",
	})
	if err != nil {
		t.Fatalf("build the worker: %v", err)
	}

	// The fixture holds a withdrawal; none of it is settleable. Idle over a
	// POPULATED database, not an empty one: over an empty one a loop that never
	// ran and a loop that ran correctly are the same observation.
	if err := worker.SettleNext(context.Background()); err != nil {
		t.Fatalf("an idle settlement tick reported %v, want nil", err)
	}

	// ...and the store really does refuse here, with the translated sentinel.
	if err := f.store.SettleNext(context.Background(), "probe"); !errors.Is(err, ErrStillLive) {
		t.Fatalf("the store's idle outcome is %v, want ErrStillLive: "+
			"this test no longer proves the wrapper absorbs anything", err)
	}

	// A cancelled context is the shutdown case, and it is emphatically not the
	// idle sentinel. A wrapper that reported nil here would tell the scheduler
	// the settlement work was done.
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := worker.SettleNext(cancelled); err == nil {
		t.Fatal("a failed settlement reported success; only the idle outcome may be absorbed")
	}
}
