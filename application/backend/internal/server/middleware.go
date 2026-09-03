package server

import (
	"log/slog"
	"net/http"
	"runtime/debug"

	"fiatless/internal/applog"
	"fiatless/internal/reqctx"
	"fiatless/pkg/utils"

	"github.com/google/uuid"
)

// maxRequestIDLength bounds a caller-chosen X-Request-ID. The value is echoed
// in the response and stamped on every log line for the request, and the
// server's MaxHeaderBytes alone would let a caller push a megabyte per line
// into log aggregation.
const maxRequestIDLength = 128

// validRequestID accepts [A-Za-z0-9._-] up to maxRequestIDLength bytes: no
// whitespace, no control characters, nothing a header or a log line has to
// escape.
func validRequestID(id string) bool {
	if id == "" || len(id) > maxRequestIDLength {
		return false
	}
	for i := 0; i < len(id); i++ {
		switch c := id[i]; {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9', c == '.', c == '_', c == '-':
		default:
			return false
		}
	}
	return true
}

// requestID injects a correlation ID into the request context and echoes it in
// the X-Request-ID response header. An incoming X-Request-ID is honoured so a
// caller (or upstream proxy) can thread its own ID through, but only within
// validRequestID's bound; anything else gets a generated one. It is mounted
// outermost so the recovery and error layers can read the ID.
func requestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("X-Request-ID")
		if !validRequestID(id) {
			id = uuid.NewString()
		}
		w.Header().Set("X-Request-ID", id)
		next.ServeHTTP(w, r.WithContext(reqctx.WithRequestID(r.Context(), id)))
	})
}

// maxRequestBody caps the request body the API will read. The JSON payloads
// here are tiny; the limit exists so an unauthenticated caller cannot exhaust
// memory with a multi-gigabyte body.
const maxRequestBody = 1 << 20 // 1 MiB

// limitBody caps the request body size via http.MaxBytesReader, so reading an
// over-large body fails (surfaced as a decode error) instead of buffering it all
// into memory.
func limitBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxRequestBody)
		next.ServeHTTP(w, r)
	})
}

// recoverPanic converts a handler panic into a logged 500. The stack trace is
// captured server-side only; the client gets the same safe body as any other
// internal error. One bad handler can no longer crash the server.
func recoverPanic(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				reqID := reqctx.RequestID(r.Context())
				applog.L().Error("panic recovered",
					slog.String("request_id", reqID),
					slog.String("method", r.Method),
					slog.String("path", r.URL.Path),
					slog.Any("panic", rec),
					slog.String("stack", string(debug.Stack())),
				)
				utils.RespondWithError(w, http.StatusInternalServerError, "internal error", reqID)
			}
		}()
		next.ServeHTTP(w, r)
	})
}
