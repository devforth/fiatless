package esplora

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/httpclient"
)

type silentIndex struct{}

func (silentIndex) RoundTrip(r *http.Request) (*http.Response, error) {
	<-r.Context().Done()
	return nil, context.Cause(r.Context())
}

// An index that takes a request and goes silent is stopped at the stall limit, not at the history worker's own timeout.
func TestASilentIndexIsStoppedAtTheStallLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		_, err := NewClient("http://index.invalid", 0, silentIndex{}).TipHeight(context.Background())
		if waited := time.Since(start); !errors.Is(err, httpclient.ErrStalled) || waited != StallTimeout {
			t.Fatalf("a silent index was left after %s with %v, want ErrStalled after %s", waited, err, StallTimeout)
		}
	})
}
