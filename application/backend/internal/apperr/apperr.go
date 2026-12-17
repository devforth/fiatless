// Package apperr maps handler errors to a status and a safe message; internal causes never reach clients.
package apperr

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/devforth/fiatless/application/backend/internal/applog"
	"github.com/devforth/fiatless/application/backend/internal/jsonresponse"
	"github.com/devforth/fiatless/application/backend/internal/reqctx"
)

type Kind int

const (
	Internal Kind = iota
	NotFound
	Invalid
	Conflict
	Unauthorized
	Unavailable
	UnsupportedMediaType
)

type Error struct {
	Kind   Kind
	Public string
	// The request field it is about, sent as error.field.
	Field string
	err   error // never sent to clients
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

// An invalid_request about one request field: a body member's JSON path or a parameter's name.
func FieldE(field, public string, cause error) *Error {
	return &Error{Kind: Invalid, Public: public, Field: field, err: cause}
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
	case UnsupportedMediaType:
		return http.StatusUnsupportedMediaType
	default:
		return http.StatusInternalServerError
	}
}

// The error code of the API specs' ErrorCode enum a kind answers with.
func (k Kind) Code() string {
	switch k {
	case NotFound:
		return "resource_not_found"
	case Invalid:
		return "invalid_request"
	case Conflict:
		return "resource_conflict"
	case Unauthorized:
		return "authentication_required"
	case Unavailable:
		return "service_unavailable"
	case UnsupportedMediaType:
		return "unsupported_media_type"
	default:
		return "internal_error"
	}
}

// Envelope is the one error body of every /api/v1 route.
type Envelope struct {
	Error     Detail `json:"error"`
	RequestID string `json:"request_id"`
}

type Detail struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	// The request field the error is about: a body member's JSON path or a query or path parameter's name.
	Field string `json:"field,omitempty"`
}

func WriteError(w http.ResponseWriter, r *http.Request, status int, detail Detail) {
	_ = jsonresponse.RespondWithJSON(w, status, Envelope{Error: detail, RequestID: reqctx.RequestID(r.Context())})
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

		kind, public, field := Internal, "internal error", ""
		if appErr, ok := errors.AsType[*Error](err); ok {
			kind, public, field = appErr.Kind, appErr.Public, appErr.Field
		}

		applog.L().Error("request failed",
			slog.String("request_id", reqctx.RequestID(r.Context())),
			slog.String("method", r.Method),
			slog.String("path", r.URL.Path),
			slog.Int("status", kind.Status()),
			slog.Any("err", err),
		)

		// The status is already on the wire; never write a second response.
		if sw.Started {
			return
		}
		if kind == Unauthorized {
			w.Header().Set("WWW-Authenticate", `Bearer realm="fiatless"`)
		}
		WriteError(w, r, kind.Status(), Detail{Code: kind.Code(), Message: public, Field: field})
	}
}
