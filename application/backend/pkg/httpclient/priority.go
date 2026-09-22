package httpclient

import "context"

type priorityKey struct{}

// Background requests take the limiter one at a time, so a foreground request waits behind at most one.
func WithBackgroundPriority(ctx context.Context) context.Context {
	return context.WithValue(ctx, priorityKey{}, true)
}

func IsBackground(ctx context.Context) bool {
	background, _ := ctx.Value(priorityKey{}).(bool)
	return background
}
