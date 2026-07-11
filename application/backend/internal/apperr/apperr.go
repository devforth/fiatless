// Package apperr is the typed HTTP error model and the handler adapter that maps
// errors to responses.
//
// Handlers return an error instead of writing one. Wrap turns an error-returning
// handler into an http.HandlerFunc: it maps the error to a status + a safe,
// client-facing message, logs the full internal chain server-side with the
// request ID, and writes the shared JSON error body. Internal causes are never
// sent to clients.
package apperr

import (
	"errors"
	"log/slog"
	"net/http"

	"fiatless/internal/applog"
	"fiatless/internal/reqctx"
	"fiatless/pkg/utils"

	"github.com/ggicci/httpin/core"
)

// Kind classifies an error for transport mapping.
type Kind int

const (
	Internal     Kind = iota // 500
	NotFound                 // 404
	Invalid                  // 400
	Conflict                 // 409
	Unauthorized             // 401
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
	default:
		return http.StatusInternalServerError
	}
}

// APIHandler is an HTTP handler that returns an error instead of writing it.
type APIHandler func(http.ResponseWriter, *http.Request) error

// statusWriter records whether the response has been started, so Wrap never
// writes a second header/body after a handler already began responding (e.g. a
// write failure partway through a successful 200).
type statusWriter struct {
	http.ResponseWriter
	started bool
}

func (sw *statusWriter) WriteHeader(code int) {
	sw.started = true
	sw.ResponseWriter.WriteHeader(code)
}

func (sw *statusWriter) Write(b []byte) (int, error) {
	sw.started = true
	return sw.ResponseWriter.Write(b)
}

// Wrap adapts an error-returning handler into an http.HandlerFunc. The logger is
// read from the process-wide applog accessor (the package-accessor tradeoff).
func Wrap(h APIHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sw := &statusWriter{ResponseWriter: w}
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

		// If the handler already started the response (e.g. a post-header write
		// failure during a successful 200), the status is on the wire — do NOT
		// write a second response.
		if sw.started {
			return
		}
		utils.RespondWithError(w, status, public, reqID)
	}
}

// HandleHTTPInError is the custom httpin error handler, registered globally via
// core.RegisterErrorHandler. httpin runs request decoding/validation BEFORE the
// Wrap adapter, so without this it would emit its own 422/500 bodies and the API
// would have multiple error shapes. This routes decode failures through the same
// shared body, logs the internal cause, and never leaks raw parser strings.
func HandleHTTPInError(w http.ResponseWriter, r *http.Request, err error) {
	reqID := reqctx.RequestID(r.Context())

	status := http.StatusBadRequest
	public := "invalid request"
	var ife *core.InvalidFieldError
	if errors.As(err, &ife) && ife.Field != "" {
		// The field name is safe to surface; the underlying cause is not.
		public = "invalid request field: " + ife.Field
	}

	applog.L().Warn("request decode failed",
		slog.String("request_id", reqID),
		slog.String("method", r.Method),
		slog.String("path", r.URL.Path),
		slog.Int("status", status),
		slog.Any("err", err),
	)
	utils.RespondWithError(w, status, public, reqID)
}
