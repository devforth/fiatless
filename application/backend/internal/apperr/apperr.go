// Package apperr maps handler errors to a status and a safe message; internal causes never reach clients.
package apperr

import (
	"errors"
	"log/slog"
	"net/http"

	"fiatless/internal/applog"
	"fiatless/internal/reqctx"
	"fiatless/pkg/utils"
)

type Kind int

const (
	Internal Kind = iota
	NotFound
	Invalid
	Conflict
	Unauthorized
	Unavailable
)

type Error struct {
	Kind   Kind
	Public string
	err    error // never sent to clients
}

func (e *Error) Error() string {
	if e.err == nil {
		return e.Public
	}
	return e.Public + ": " + e.err.Error()
}

func (e *Error) Unwrap() error { return e.err }

func E(kind Kind, public string, cause error) *Error {
	return &Error{Kind: kind, Public: public, err: cause}
}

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

type APIHandler func(http.ResponseWriter, *http.Request) error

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
