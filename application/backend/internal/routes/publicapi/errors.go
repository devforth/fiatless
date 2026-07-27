// Package publicapi implements the chain-neutral external HTTP contract. It is
// intentionally isolated from the legacy chain-specific route adapters.
package publicapi

import (
	"errors"
	"log/slog"
	"net/http"

	"fiatless/internal/applog"
	"fiatless/internal/repositories"
	"fiatless/internal/reqctx"
	"fiatless/pkg/utils"
)

type errorCode string

const (
	errorCodeInternal               errorCode = "internal_error"
	errorCodeUnauthorized           errorCode = "authentication_required"
	errorCodeInvalidRequest         errorCode = "invalid_request"
	errorCodeUnsupportedMediaType   errorCode = "unsupported_media_type"
	errorCodeNotFound               errorCode = "resource_not_found"
	errorCodeConflict               errorCode = "resource_conflict"
	errorCodeIdempotencyRequired    errorCode = "idempotency_key_required"
	errorCodeIdempotencyConflict    errorCode = "idempotency_key_conflict"
	errorCodeIdempotencyInProgress  errorCode = "idempotency_in_progress"
	errorCodeAssetUnavailable       errorCode = "asset_unavailable"
	errorCodeInvalidAmountPrecision errorCode = "invalid_amount_precision"
	errorCodeWebhooksUnavailable    errorCode = "webhooks_unavailable"
)

type codedError struct {
	status  int
	code    errorCode
	message string
	cause   error
}

func (e *codedError) Error() string {
	if e.cause == nil {
		return e.message
	}
	return e.message + ": " + e.cause.Error()
}

func (e *codedError) Unwrap() error { return e.cause }

func apiError(status int, code errorCode, message string, cause error) *codedError {
	return &codedError{status: status, code: code, message: message, cause: cause}
}

type errorDetail struct {
	Code    errorCode `json:"code"`
	Message string    `json:"message"`
}

type errorEnvelope struct {
	Error     errorDetail `json:"error"`
	RequestID string      `json:"request_id"`
}

type apiHandler func(http.ResponseWriter, *http.Request) error

type responseStateWriter struct {
	http.ResponseWriter
	started bool
}

func (w *responseStateWriter) WriteHeader(status int) {
	w.started = true
	w.ResponseWriter.WriteHeader(status)
}

func (w *responseStateWriter) Write(body []byte) (int, error) {
	w.started = true
	return w.ResponseWriter.Write(body)
}

// adaptError keeps the public, coded error contract local to this module. The
// legacy apperr adapter intentionally remains unchanged.
func adaptError(handler apiHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		state := &responseStateWriter{ResponseWriter: w}
		err := handler(state, r)
		if err == nil {
			return
		}

		mapped := mapError(err)
		requestID := reqctx.RequestID(r.Context())
		applog.L().Error("public API request failed",
			slog.String("request_id", requestID),
			slog.String("method", r.Method),
			slog.String("path", r.URL.Path),
			slog.Int("status", mapped.status),
			slog.String("code", string(mapped.code)),
			slog.Any("err", err),
		)

		if state.started {
			return
		}
		if mapped.status == http.StatusUnauthorized {
			w.Header().Set("WWW-Authenticate", `Bearer realm="fiatless"`)
		}
		_ = utils.RespondWithJSON(w, mapped.status, errorEnvelope{
			Error: errorDetail{
				Code:    mapped.code,
				Message: mapped.message,
			},
			RequestID: requestID,
		})
	}
}

func mapError(err error) *codedError {
	var coded *codedError
	if errors.As(err, &coded) {
		return coded
	}

	switch {
	case errors.Is(err, repositories.ErrExternalAPINotFound):
		return apiError(http.StatusNotFound, errorCodeNotFound, "resource not found", err)
	case errors.Is(err, repositories.ErrIdempotencyConflict):
		return apiError(http.StatusConflict, errorCodeIdempotencyConflict, "idempotency key was already used for a different request", err)
	case errors.Is(err, repositories.ErrIdempotencyInProgress):
		return apiError(http.StatusConflict, errorCodeIdempotencyInProgress, "an idempotent request with this key is still processing", err)
	case errors.Is(err, repositories.ErrExternalAPIConflict):
		return apiError(http.StatusConflict, errorCodeConflict, "resource conflict", err)
	case errors.Is(err, repositories.ErrAmountPrecision):
		return apiError(http.StatusUnprocessableEntity, errorCodeInvalidAmountPrecision, "amount precision is not supported by the asset", err)
	case errors.Is(err, repositories.ErrAssetUnavailable):
		return apiError(http.StatusUnprocessableEntity, errorCodeAssetUnavailable, "asset is not available for this operation", err)
	case errors.Is(err, repositories.ErrExternalAPIInvalid):
		return apiError(http.StatusBadRequest, errorCodeInvalidRequest, "invalid request", err)
	default:
		return apiError(http.StatusInternalServerError, errorCodeInternal, "internal error", err)
	}
}
