package xrploutbound

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

// Settlement links a broadcast withdrawal to what the scanner already recorded.
// It is a database step and has no business calling the node; this stub says so
// out loud, and fails the test rather than returning a plausible zero value.
type settlementOnlyNode struct{ t *testing.T }

func (n settlementOnlyNode) AccountState(context.Context, string) (AccountState, error) {
	n.t.Error("settlement read the account state; it is a database step")
	return AccountState{}, nil
}

func (n settlementOnlyNode) NetworkReserve(context.Context) (NetworkReserve, error) {
	n.t.Error("settlement read the network reserve; it is a database step")
	return NetworkReserve{}, nil
}

func (n settlementOnlyNode) TrustLine(context.Context, string, string, string) (TrustLine, error) {
	n.t.Error("settlement read a trust line; it is a database step")
	return TrustLine{}, nil
}

func (n settlementOnlyNode) Submit(context.Context, string) (SendOutcome, string, error) {
	n.t.Error("settlement submitted to the node; it is a database step")
	return SendOutcome(""), "", nil
}

// Store.SettleNext is exercised by eight tests in this package. Worker.SettleNext
// -- the wrapper the scheduler actually calls -- was exercised by none.
//
// The wrapper has exactly one job: an empty settlement queue is the ordinary
// state of a lane, not a fault, so it is absorbed; everything else is a fault
// and must reach the scheduler. Get that backwards in the swallowing direction
// and a lane that can no longer settle reports a healthy tick forever.
func TestSettlementAbsorbsTheIdleOutcomeAndNothingElse(t *testing.T) {
	f := newFixture(t)
	worker, err := NewWorker(f.store, settlementOnlyNode{t: t}, f.signer, WorkerConfig{
		Owner: "xrpl-settlement", ProviderID: "rippled",
		NetworkIDs: []uuid.UUID{f.blockchainID}, LeaseDuration: 5 * time.Minute,
		LedgerWindow: 20, FeeDrops: 12,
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
