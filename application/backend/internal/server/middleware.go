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

// maxRequestIDLength bounds a caller-chosen X-Request-ID, which is stamped on
// every log line; MaxHeaderBytes alone would allow a megabyte per line.
const maxRequestIDLength = 128

// validRequestID accepts [A-Za-z0-9._-] up to maxRequestIDLength bytes:
// nothing a header or a log line has to escape.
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

// requestID injects a correlation ID into the context and echoes it in
// X-Request-ID; a valid incoming ID is honoured, anything else gets a
// generated one. Mounted outermost so the recovery and error layers can read it.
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

// maxRequestBody caps the request body so an unauthenticated caller cannot
// exhaust memory; the JSON payloads here are tiny.
const maxRequestBody = 1 << 20 // 1 MiB

// limitBody caps the request body via http.MaxBytesReader; an over-large body
// surfaces as a decode error.
func limitBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxRequestBody)
		next.ServeHTTP(w, r)
	})
}

// recoverPanic converts a handler panic into a logged 500; the stack trace
// stays server-side.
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
