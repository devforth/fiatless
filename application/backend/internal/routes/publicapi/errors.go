package publicapi

import (
	"errors"
	"log/slog"
	"net/http"
	"slices"

	"github.com/devforth/fiatless/application/backend/internal/apperr"
	"github.com/devforth/fiatless/application/backend/internal/applog"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/reqctx"
)

type errorCode string

const (
	errorCodeInternal               errorCode = "internal_error"
	errorCodeUnauthorized           errorCode = "authentication_required"
	errorCodeInvalidRequest         errorCode = "invalid_request"
	errorCodeUnsupportedMediaType   errorCode = "unsupported_media_type"
	errorCodeNotFound               errorCode = "resource_not_found"
	errorCodeConflict               errorCode = "resource_conflict"
	errorCodeAssetUnavailable       errorCode = "asset_unavailable"
	errorCodeInvalidAmountPrecision errorCode = "invalid_amount_precision"
	errorCodeAmountBelowDustLimit   errorCode = "amount_below_dust_limit"
	errorCodeServiceUnavailable     errorCode = "service_unavailable"
	// Written by the server's authorization middleware, before any handler runs.
	errorCodePermissionDenied errorCode = "permission_denied"
	// The 409s a repositories.ConflictError names.
	errorCodeNetworkHalted               errorCode = "network_halted"
	errorCodeWebhookEndpointLimitReached errorCode = "webhook_endpoint_limit_reached"
	errorCodeWebhookEndpointDisabled     errorCode = "webhook_endpoint_disabled"
	errorCodeWebhookDeliveryNotFailed    errorCode = "webhook_delivery_not_failed"
	errorCodePaymentNotConfirmed         errorCode = "payment_not_confirmed"
	errorCodeDestinationNotAllowed       errorCode = "destination_not_allowed"
)

type codedError struct {
	status  int
	code    errorCode
	message string
	// The request field the error names, as error.field: a body member's JSON path or a parameter's name.
	field string
	cause error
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

// An invalid_request about one request field, which error.field names.
func fieldError(field, message string, cause error) *codedError {
	refused := apiError(http.StatusBadRequest, errorCodeInvalidRequest, message, cause)
	refused.field = field
	return refused
}

type apiHandler func(http.ResponseWriter, *http.Request) error

func adaptError(handler apiHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		state := &apperr.StatusWriter{ResponseWriter: w}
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

		if state.Started {
			return
		}
		if mapped.status == http.StatusUnauthorized {
			w.Header().Set("WWW-Authenticate", `Bearer realm="fiatless"`)
		}
		apperr.WriteError(w, r, mapped.status, apperr.Detail{Code: string(mapped.code), Message: mapped.message, Field: mapped.field})
	}
}

func mapError(err error) *codedError {
	if coded, ok := errors.AsType[*codedError](err); ok {
		return coded
	}
	// Only a code the spec's ErrorCode lists; another reads as resource_conflict.
	var conflict *repositories.ConflictError
	if errors.As(err, &conflict) && slices.Contains([]errorCode{errorCodeNetworkHalted,
		errorCodeWebhookEndpointLimitReached, errorCodeWebhookEndpointDisabled, errorCodeWebhookDeliveryNotFailed,
		errorCodePaymentNotConfirmed, errorCodeConflict},
		errorCode(conflict.Code)) {
		return apiError(http.StatusConflict, errorCode(conflict.Code), conflict.Message, err)
	}
	mapped := mapStoreError(err)
	if named, ok := errors.AsType[*repositories.FieldError](err); ok {
		mapped.field, mapped.message = named.Field, named.Message
	}
	return mapped
}

func mapStoreError(err error) *codedError {
	switch {
	case errors.Is(err, repositories.ErrExternalAPINotFound):
		return apiError(http.StatusNotFound, errorCodeNotFound, "resource not found", err)
	case errors.Is(err, repositories.ErrWithdrawalExternalIDConflict):
		return apiError(http.StatusConflict, errorCodeConflict,
			"external_id was already used for a payout with another asset, amount, destination or fee_policy", err)
	case errors.Is(err, repositories.ErrExternalAPIConflict):
		return apiError(http.StatusConflict, errorCodeConflict, "resource conflict", err)
	case errors.Is(err, repositories.ErrAmountPrecision):
		return apiError(http.StatusUnprocessableEntity, errorCodeInvalidAmountPrecision, "amount precision is not supported by the asset", err)
	case errors.Is(err, repositories.ErrAmountBelowDust):
		return apiError(http.StatusUnprocessableEntity, errorCodeAmountBelowDustLimit,
			"amount is below the dust limit of the destination's address type", err)
	case errors.Is(err, repositories.ErrWithdrawalsOff):
		return apiError(http.StatusUnprocessableEntity, errorCodeAssetUnavailable, "payouts of this asset are off", err)
	case errors.Is(err, repositories.ErrAssetUnavailable):
		return apiError(http.StatusUnprocessableEntity, errorCodeAssetUnavailable, "asset is not available for this operation", err)
	case errors.Is(err, repositories.ErrOwnDestination):
		mapped := apiError(http.StatusUnprocessableEntity, errorCodeDestinationNotAllowed,
			"destination.address belongs to this install", err)
		mapped.field = "destination.address"
		return mapped
	case errors.Is(err, repositories.ErrExternalAPIInvalid):
		return apiError(http.StatusBadRequest, errorCodeInvalidRequest, "invalid request", err)
	case errors.Is(err, repositories.ErrServiceUnavailable):
		return apiError(http.StatusServiceUnavailable, errorCodeServiceUnavailable, "service unavailable; retry later", err)
	default:
		return apiError(http.StatusInternalServerError, errorCodeInternal, "internal error", err)
	}
}
