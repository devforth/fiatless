package tron

import (
	"context"
	"errors"
	"testing"
)

// TestCancellationDoesNotConsumeAnAttempt closes R1's cancellation clause for
// Tron.
//
// A cancelled context is the worker shutting down or a lease expiring, not a
// wallet with a problem. Charging it to the wallet's failure budget would kill
// healthy wallets on every deploy: a few restarts during a long backfill would
// exhaust max_attempts and leave the wallet 'failed' with nothing wrong.
//
// The assertion is errors.Is rather than a type check because that is the exact
// predicate the worker uses to decide (worker.go callFailure). What it therefore
// forbids is an adapter that SEVERS the unwrap chain — formatting the
// cancellation into a fresh error instead of wrapping it — which is the shape
// that would silently turn every shutdown into a consumed attempt.
//
// Two cases, because the transport picks between them by race. Only "reports a
// truncated body" is the one that used to strand the wallet: a body cut short by
// our own shutdown reaches the JSON decoder as "unexpected end of JSON input",
// which classifyAdapterError read as a permanent malformed observation. A
// fixture that only ever injects context.Canceled makes the right and the wrong
// answer identical and proves nothing.
func TestCancellationDoesNotConsumeAnAttempt(t *testing.T) {
	for _, testCase := range []struct {
		name        string
		providerErr error
	}{
		{"provider reports the cancellation", context.Canceled},
		{"provider reports a truncated body", errors.New("tronscan account/transaction: malformed response: unexpected end of JSON input")},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			adapter, blockchainID := newTestAdapter(t,
				&stubDiscovery{err: testCase.providerErr, cancel: cancel}, &stubBlocks{}, nil)
			_, err := adapter.FetchPage(ctx, testJob(t, blockchainID, 1000, nil))
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("got %v, want the cancellation to reach the worker's own "+
					"errors.Is(context.Canceled) check unbroken", err)
			}
		})
	}
}
