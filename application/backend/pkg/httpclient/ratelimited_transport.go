package httpclient

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// RateLimitedTransport wraps an http.RoundTripper with rate limiting.
type RateLimitedTransport struct {
	baseTransport http.RoundTripper
	limiter       *rate.Limiter // Pointer, can be nil
	mu            sync.RWMutex
	// background serialises the token reservations of background requests
	// (see WithBackgroundPriority): the scanner's prefetch keeps several
	// block reads in flight under the same limiter as the scanner's own head
	// read, and admitted first come first served the head read waited behind
	// every one of them. Held while one background request waits for its
	// token, so a foreground request is queued behind at most one.
	background sync.Mutex
}

// NewRateLimitedTransport creates a new transport with rate limiting.
// If rps <= 0, rate limiting is disabled.
// If base is nil, http.DefaultTransport is used.
func NewRateLimitedTransport(rps float64, base http.RoundTripper) *RateLimitedTransport {
	if base == nil {
		base = http.DefaultTransport
	}

	rt := &RateLimitedTransport{
		baseTransport: base,
	}

	if rps > 0 {
		rt.limiter = rate.NewLimiter(rate.Limit(rps), 1) // Burst size 1
	}

	return rt
}

// RoundTrip executes a single HTTP transaction, applying rate limiting if enabled.
func (t *RateLimitedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx := req.Context()

	t.mu.RLock()
	limiter := t.limiter
	t.mu.RUnlock()

	// Apply rate limit only if limiter exists (is not nil)
	if limiter != nil {
		if err := t.awaitToken(ctx, limiter); err != nil {
			return nil, err
		}
	}

	return t.baseTransport.RoundTrip(req)
}

// awaitToken blocks until limiter grants one token or ctx ends. It reserves
// rather than calling limiter.Wait: Wait refuses at once when the queue ahead
// is longer than the context's deadline, and a request that would have been
// cut by its deadline is a deadline, not a refusal; the caller reads ctx.Err.
// The abandoned reservation's token goes back to the limiter.
func (t *RateLimitedTransport) awaitToken(ctx context.Context, limiter *rate.Limiter) error {
	if IsBackground(ctx) {
		t.background.Lock()
		defer t.background.Unlock()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	reservation := limiter.Reserve()
	if !reservation.OK() {
		return errors.New("rate limit: request exceeds the limiter's burst")
	}
	delay := reservation.Delay()
	if delay <= 0 {
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		reservation.Cancel()
		return ctx.Err()
	}
}

// UpdateRPS updates the rate limit.
// If rps <= 0, rate limiting is disabled.
func (t *RateLimitedTransport) UpdateRPS(rps float64) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if rps <= 0 {
		t.limiter = nil
	} else {
		if t.limiter == nil {
			t.limiter = rate.NewLimiter(rate.Limit(rps), 1)
		} else {
			t.limiter.SetLimit(rate.Limit(rps))
		}
	}
}

// CancelRequest cancels an in-flight request by closing its connection.
// Implements the optional CancelRequest method from http.RoundTripper.
func (t *RateLimitedTransport) CancelRequest(req *http.Request) {
	type canceler interface {
		CancelRequest(*http.Request)
	}
	if cr, ok := t.baseTransport.(canceler); ok {
		cr.CancelRequest(req)
	}
}
