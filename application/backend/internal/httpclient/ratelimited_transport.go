package httpclient

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

type RateLimitedTransport struct {
	baseTransport http.RoundTripper
	limiter       *rate.Limiter // nil disables limiting
	// Held while one background request waits for its token, so a foreground request waits behind at most one.
	background sync.Mutex
}

// rps <= 0 disables limiting; a nil base uses DefaultTransport.
func NewRateLimitedTransport(rps float64, base http.RoundTripper) *RateLimitedTransport {
	if base == nil {
		base = DefaultTransport
	}

	rt := &RateLimitedTransport{
		baseTransport: base,
	}

	if rps > 0 {
		rt.limiter = rate.NewLimiter(rate.Limit(rps), 1)
	}

	return rt
}

func (t *RateLimitedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx := req.Context()

	if t.limiter != nil {
		if err := AwaitToken(ctx, t.limiter, &t.background); err != nil {
			return nil, err
		}
	}

	response, err := t.baseTransport.RoundTrip(req)
	if budget := ReadBudgetOf(ctx); budget != nil && err == nil && response != nil && response.Body != nil {
		response.Body = &budgetedBody{ReadCloser: response.Body, budget: budget}
	}
	return response, err
}

// Reserve, not Wait: Wait refuses at once when the queue outlasts the deadline, which reads as a node failure.
// A background request holds background while it waits, so a foreground one waits behind at most one.
func AwaitToken(ctx context.Context, limiter *rate.Limiter, background *sync.Mutex) error {
	if IsBackground(ctx) {
		background.Lock()
		defer background.Unlock()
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

func (t *RateLimitedTransport) CancelRequest(req *http.Request) {
	type canceler interface {
		CancelRequest(*http.Request)
	}
	if cr, ok := t.baseTransport.(canceler); ok {
		cr.CancelRequest(req)
	}
}
