package bitcoin

import (
	"context"
	"errors"
	"testing"
)

// The transport returns either the cancellation or a body cut short by it, by race; both must reach
// the worker's errors.Is(context.Canceled) check, or every deploy costs an attempt.
func TestCancellationDoesNotConsumeAnAttempt(t *testing.T) {
	for _, testCase := range []struct {
		name    string
		walkErr error
	}{
		{"provider reports the cancellation", context.Canceled},
		{"provider reports a truncated body", errors.New("esplora address txs: malformed response: unexpected end of JSON input")},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			adapter, blockchainID := newTestAdapter(t,
				&stubDiscovery{walkErr: testCase.walkErr, tip: 2000, cancel: cancel},
				&stubBlocks{})
			_, err := adapter.FetchPage(ctx, testJob(t, blockchainID, 1000, nil))
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("got %v, want the cancellation to reach the worker's own "+
					"errors.Is(context.Canceled) check unbroken", err)
			}
		})
	}
}
