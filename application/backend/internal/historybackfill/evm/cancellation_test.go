package evm

import (
	"context"
	"errors"
	"net/http"
	"testing"
)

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
