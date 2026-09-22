package tron

import (
	"context"
	"errors"
	"testing"
)

// The transport returns either the cancellation or a body cut short by it, by race; both must reach
// the worker's errors.Is(context.Canceled) check, or every deploy costs an attempt.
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
