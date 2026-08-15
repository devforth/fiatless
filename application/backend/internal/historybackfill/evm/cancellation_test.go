package evm

import (
	"context"
	"errors"
	"net/http"
	"testing"
)

// TestCancellationDoesNotConsumeAnAttempt closes R1's cancellation clause for
// EVM. Solana and XRPL had this; EVM, Tron and Bitcoin did not.
//
// A cancelled context is the worker shutting down or a lease expiring, not a
// wallet with a problem. Charging it to the wallet's failure budget would kill
// healthy wallets on every deploy: a few restarts during a long backfill would
// exhaust max_attempts and leave the wallet 'failed' with nothing wrong.
//
// The cancellation arrives the way it does in production — DURING a provider
// call, not before one — by having the indexer cancel the context before it
// answers. Cancelling beforehand would only prove that FetchPage checks ctx.Err()
// on entry, which is not the path a shutdown mid-backfill takes.
//
// The assertion is errors.Is because that is the exact predicate the worker uses
// to decide (worker.go callFailure). What it forbids is a path that SEVERS the
// unwrap chain — formatting the cancellation into a fresh error instead of
// wrapping it — which would silently turn every shutdown into a consumed attempt.
func TestCancellationDoesNotConsumeAnAttempt(t *testing.T) {
	chain := newNodeChain(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	adapter, _ := testAdapter(t, chain, StreamTxList, 1, nativeSnapshot(),
		func(w http.ResponseWriter, _ *http.Request) {
			// The worker is shutting down while this request is in flight.
			cancel()
		})

	_, err := adapter.FetchPage(ctx, testJob(t, chain, StreamTxList))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want the cancellation to reach the worker's own "+
			"errors.Is(context.Canceled) check unbroken", err)
	}
}
