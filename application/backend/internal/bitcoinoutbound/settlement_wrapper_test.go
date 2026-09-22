package bitcoinoutbound

import (
	"context"
	"errors"
	"testing"
)

// Store.SettleNext is exercised by ten tests in this package. Worker.SettleNext
// -- the wrapper the scheduler actually calls -- was exercised by none.
//
// The wrapper has exactly one job: an empty settlement queue is the ordinary
// state of a lane, not a fault, so it is absorbed; everything else is a fault
// and must reach the scheduler. Get that backwards in the swallowing direction
// and a lane that can no longer settle reports a healthy tick forever.
func TestSettlementAbsorbsTheIdleOutcomeAndNothingElse(t *testing.T) {
	f := newOutboundFixture(t)
	node := &stubNode{}
	worker := f.worker(t, node, &stubFees{rate: 10})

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

	// Settlement links a broadcast withdrawal to what the scanner already
	// recorded. It is a database step, and a settlement that reached for the
	// network would be spending node calls to learn what is already in hand.
	if node.calls != 0 {
		t.Fatalf("settlement broadcast %d times; it is a database step", node.calls)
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
