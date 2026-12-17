package grpcclient

import (
	"context"
	"sync"

	"github.com/devforth/fiatless/application/backend/internal/httpclient"

	"golang.org/x/time/rate"
	"google.golang.org/grpc"
)

type RateLimitedInterceptor struct {
	limiter *rate.Limiter
	mu      sync.RWMutex
	// Held while one background call (a prefetch, a sweep burst's) waits: a foreground call waits behind at most one.
	background sync.Mutex
}

func NewRateLimitedInterceptor(rps float64) *RateLimitedInterceptor {
	var limiter *rate.Limiter
	if rps > 0 {
		limiter = rate.NewLimiter(rate.Limit(rps), 1)
	}
	return &RateLimitedInterceptor{
		limiter: limiter,
	}
}

func (r *RateLimitedInterceptor) UnaryClientInterceptor() grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		r.mu.RLock()
		limiter := r.limiter
		r.mu.RUnlock()

		if limiter != nil {
			if err := httpclient.AwaitToken(ctx, limiter, &r.background); err != nil {
				return err
			}
		}

		return invoker(ctx, method, req, reply, cc, opts...)
	}
}
