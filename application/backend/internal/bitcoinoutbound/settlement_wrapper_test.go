package bitcoinoutbound

import (
	"context"
	"errors"
	"testing"
)

func TestSettlementAbsorbsTheIdleOutcomeAndNothingElse(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	node := &stubNode{}
	worker := f.worker(t, node, &stubFees{rate: 10})

	// Idle over a populated database: over an empty one, never-ran and ran-correctly look the same.
	if err := worker.SettleNext(context.Background()); err != nil {
		t.Fatalf("an idle settlement tick reported %v, want nil", err)
	}

	if err := f.store.SettleNext(context.Background(), "probe"); !errors.Is(err, ErrNothingToSettle) {
		t.Fatalf("the store's idle outcome is %v, want ErrNothingToSettle: "+
			"this test no longer proves the wrapper absorbs anything", err)
	}

	if node.calls != 0 {
		t.Fatalf("settlement broadcast %d times; it is a database step", node.calls)
	}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := worker.SettleNext(cancelled); err == nil {
		t.Fatal("a failed settlement reported success; only the idle outcome may be absorbed")
	}
}
