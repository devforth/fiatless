package httpclient

import "context"

type priorityKey struct{}

// WithBackgroundPriority marks the requests made under ctx as background
// work: a RateLimitedTransport admits them one token at a time, so a request
// made under any other context is queued behind at most one of them. The
// scanner's prefetch runs under it; the scanner's own reads do not.
func WithBackgroundPriority(ctx context.Context) context.Context {
	return context.WithValue(ctx, priorityKey{}, true)
}

// IsBackground reports whether ctx was marked by WithBackgroundPriority.
func IsBackground(ctx context.Context) bool {
	background, _ := ctx.Value(priorityKey{}).(bool)
	return background
}
