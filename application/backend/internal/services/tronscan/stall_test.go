package tronscan

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/httpclient"
)

// A Tronscan that takes a request and goes silent is stopped at the stall limit, not at the history worker's own timeout.
func TestASilentTronscanIsStoppedAtTheStallLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		silent := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			<-r.Context().Done()
			return nil, context.Cause(r.Context())
		})
		start := time.Now()
		_, err := NewClient("http://tronscan.invalid", "", 0, silent).LatestBlock(context.Background())
		if waited := time.Since(start); !errors.Is(err, httpclient.ErrStalled) || waited != StallTimeout {
			t.Fatalf("a silent Tronscan was left after %s with %v, want ErrStalled after %s", waited, err, StallTimeout)
		}
	})
}
