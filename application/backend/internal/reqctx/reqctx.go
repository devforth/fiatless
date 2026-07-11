// Package reqctx carries the per-request correlation ID through context.Context.
// It lives in its own package so both the HTTP middleware (which sets the ID)
// and the apperr adapter (which reads it) can depend on it without an import
// cycle.
package reqctx

import "context"

type ctxKey struct{}

// WithRequestID returns a copy of ctx carrying the request ID.
func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, ctxKey{}, id)
}

// RequestID returns the request ID stored in ctx, or "" if none is set.
func RequestID(ctx context.Context) string {
	id, _ := ctx.Value(ctxKey{}).(string)
	return id
}
