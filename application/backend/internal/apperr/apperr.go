// Package apperr is the typed HTTP error model: handlers return an error, and
// Wrap maps it to a status and a safe message, logging the full chain
// server-side. Internal causes are never sent to clients.
package apperr

import (
	"errors"
	"log/slog"
	"net/http"

	"fiatless/internal/applog"
	"fiatless/internal/reqctx"
	"fiatless/pkg/utils"
)

// Kind classifies an error for transport mapping.
type Kind int

const (
	Internal     Kind = iota // 500
	NotFound                 // 404
	Invalid                  // 400
	Conflict                 // 409
	Unauthorized             // 401
	Unavailable              // 503: a dependency (a chain node) did not answer
)

// Error is a transport-aware error: a safe public message plus a wrapped
// internal cause that is logged but never sent to clients.
type Error struct {
	Kind   Kind
	Public string // safe, client-facing message
	err    error  // wrapped internal cause (never sent to clients)
}

func (e *Error) Error() string {
	if e.err == nil {
		return e.Public
	}
	return e.Public + ": " + e.err.Error()
}

func (e *Error) Unwrap() error { return e.err }

// E builds an *Error. cause may be nil when there is no underlying error.
func E(kind Kind, public string, cause error) *Error {
	return &Error{Kind: kind, Public: public, err: cause}
}

// Status maps a Kind to its HTTP status code.
func (k Kind) Status() int {
	switch k {
	case NotFound:
		return http.StatusNotFound
	case Invalid:
		return http.StatusBadRequest
	case Conflict:
		return http.StatusConflict
	case Unauthorized:
		return http.StatusUnauthorized
	case Unavailable:
		return http.StatusServiceUnavailable
	default:
		return http.StatusInternalServerError
	}
}

// APIHandler is an HTTP handler that returns an error instead of writing it.
type APIHandler func(http.ResponseWriter, *http.Request) error

// StatusWriter records whether the response has started, so an error adapter
// never writes a second header/body after a handler already began responding.
// Wrap uses it; so does the public API's own adapter, which needs the same
// guard around a different error envelope.
type StatusWriter struct {
	http.ResponseWriter
	Started bool
}

func (sw *StatusWriter) WriteHeader(code int) {
	sw.Started = true
	sw.ResponseWriter.WriteHeader(code)
}

func (sw *StatusWriter) Write(b []byte) (int, error) {
	sw.Started = true
	return sw.ResponseWriter.Write(b)
}

// Wrap adapts an error-returning handler into an http.HandlerFunc.
func Wrap(h APIHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sw := &StatusWriter{ResponseWriter: w}
		err := h(sw, r)
		if err == nil {
			return
		}

		reqID := reqctx.RequestID(r.Context())

		status, public := http.StatusInternalServerError, "internal error"
		var appErr *Error
		if errors.As(err, &appErr) {
			status, public = appErr.Kind.Status(), appErr.Public
		}

		// Full chain stays server-side.
		applog.L().Error("request failed",
			slog.String("request_id", reqID),
			slog.String("method", r.Method),
			slog.String("path", r.URL.Path),
			slog.Int("status", status),
			slog.Any("err", err),
		)

		// The status is already on the wire; never write a second response.
		if sw.Started {
			return
		}
		utils.RespondWithError(w, status, public, reqID)
	}
}
