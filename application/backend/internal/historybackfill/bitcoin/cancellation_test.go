package bitcoin

import (
	"context"
	"errors"
	"testing"
)

// TestCancellationDoesNotConsumeAnAttempt closes R1's cancellation clause for
// Bitcoin. Solana and XRPL had this; Bitcoin, Tron and EVM did not.
//
// A cancelled context is the worker shutting down or a lease expiring, not a
// wallet with a problem. Charging it to the wallet's failure budget would kill
// healthy wallets on every deploy: a few restarts during a long backfill would
// exhaust max_attempts and leave the wallet 'failed' with nothing wrong.
//
// The assertion is errors.Is rather than a type check because that is the exact
// predicate the worker uses to decide (worker.go:319). What it therefore forbids
// is an adapter that SEVERS the unwrap chain — formatting the cancellation into a
// fresh error instead of wrapping it — which is the shape that would silently
// turn every shutdown into a consumed attempt.
func TestCancellationDoesNotConsumeAnAttempt(t *testing.T) {
	adapter, blockchainID := newTestAdapter(t,
		&stubDiscovery{walkErr: context.Canceled, tip: 2000}, &stubBlocks{})
	_, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want the cancellation to reach the worker's own "+
			"errors.Is(context.Canceled) check unbroken", err)
	}
}
