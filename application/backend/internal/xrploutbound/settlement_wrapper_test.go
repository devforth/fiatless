package xrploutbound

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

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

func (n settlementOnlyNode) Simulate(context.Context, map[string]any) (string, error) {
	n.t.Error("settlement simulated a payment; it is a database step")
	return "", nil
}

func TestSettlementAbsorbsTheIdleOutcomeAndNothingElse(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	worker, err := NewWorker(f.store, settlementOnlyNode{t: t}, f.signer, WorkerConfig{
		Owner: "xrpl-settlement", ProviderID: "rippled",
		NetworkIDs: []uuid.UUID{f.blockchainID}, LeaseDuration: 5 * time.Minute,
		LedgerWindow: 20, FeeDrops: 12,
	})
	if err != nil {
		t.Fatalf("build the worker: %v", err)
	}

	// Idle over a populated database: over an empty one a loop that never ran looks the same.
	if err := worker.SettleNext(context.Background()); err != nil {
		t.Fatalf("an idle settlement tick reported %v, want nil", err)
	}

	if err := f.store.SettleNext(context.Background(), "probe"); !errors.Is(err, ErrNothingToSettle) {
		t.Fatalf("the store's idle outcome is %v, want ErrNothingToSettle: "+
			"this test no longer proves the wrapper absorbs anything", err)
	}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := worker.SettleNext(cancelled); err == nil {
		t.Fatal("a failed settlement reported success; only the idle outcome may be absorbed")
	}
}
