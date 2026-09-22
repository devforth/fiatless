package solanaoutbound

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

// Solana's store reports an idle queue as ErrStillLive, not outbound.ErrNothingToSettle.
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

	// Idle over a populated database: over an empty one a loop that never ran looks the same.
	if err := worker.SettleNext(context.Background()); err != nil {
		t.Fatalf("an idle settlement tick reported %v, want nil", err)
	}

	if err := f.store.SettleNext(context.Background(), "probe"); !errors.Is(err, ErrStillLive) {
		t.Fatalf("the store's idle outcome is %v, want ErrStillLive: "+
			"this test no longer proves the wrapper absorbs anything", err)
	}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := worker.SettleNext(cancelled); err == nil {
		t.Fatal("a failed settlement reported success; only the idle outcome may be absorbed")
	}
}
