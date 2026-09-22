package tronoutbound

import (
	"context"
	"errors"
	"testing"
)

// Store.SettleNext is exercised by six tests in this package. Worker.SettleNext
// -- the seven-line wrapper the scheduler actually calls -- was exercised by
// none, on this lane and on three others.
//
// The wrapper has exactly one job: an empty settlement queue is the ordinary
// state of a lane, not a fault, so it is absorbed; everything else is a fault
// and must reach the scheduler. Get that backwards in the swallowing direction
// -- `return nil` whatever happened -- and a lane that can no longer settle
// reports a healthy tick forever, which is the shape of failure this repo has
// already shipped five times.
func TestSettlementAbsorbsTheIdleOutcomeAndNothingElse(t *testing.T) {
	f := newAdoptionFixture(t)
	worker := f.worker(t)

	// The fixture holds a withdrawal; none of it is settleable. Idle over a
	// POPULATED database, not an empty one: over an empty one a loop that never
	// ran and a loop that ran correctly are the same observation.
	if err := worker.SettleNext(context.Background()); err != nil {
		t.Fatalf("an idle settlement tick reported %v, want nil", err)
	}

	// ...and the store really does refuse here, so the nil above is the wrapper
	// absorbing a sentinel rather than a store that had nothing to say.
	if err := f.store.SettleNext(context.Background(), "probe"); !errors.Is(err, ErrNothingToSettle) {
		t.Fatalf("the store's idle outcome is %v, want ErrNothingToSettle: "+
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
