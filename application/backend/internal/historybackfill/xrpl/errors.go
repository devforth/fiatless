package xrpl

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"

	chainxrpl "fiatless/internal/chainsync/xrpl"
	"fiatless/internal/historybackfill"
)

// classifyAdapterError decides retryable versus permanent, once, at the boundary
// of the adapter.
//
// The distinction is not cosmetic: a retryable failure consumes an attempt and
// comes back, a permanent one writes a terminal `failed` state that a human has
// to clear. Guessing wrong in the safe-looking direction — calling everything
// retryable — means a wallet whose node genuinely rejects it burns its whole
// attempt budget before anyone is told.
func classifyAdapterError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if abandoned := historybackfill.AbandonedRead(ctx, err); abandoned != nil {
		return abandoned
	}
	var safe *historybackfill.SafeError
	if errors.As(err, &safe) {
		return err
	}
	// Cancellation is the worker shutting down or a lease expiring. It is neither
	// a node fault nor a permanent one, and must not consume an attempt.
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var provider *providerCallFailure
	if errors.As(err, &provider) {
		return classifyProviderError(provider.Unwrap())
	}
	return permanentFailure("history_xrpl_malformed_observation", err)
}

type providerCallFailure struct{ cause error }

func (e *providerCallFailure) Error() string {
	return "historical XRPL node call failed: " + e.cause.Error()
}
func (e *providerCallFailure) Unwrap() error { return e.cause }

// providerCall marks an error as coming from the node, so the classifier can
// tell a transport problem from a malformed observation. Without the wrapper
// both look like "some error from inside FetchPage".
func providerCall(err error) error {
	if err == nil {
		return nil
	}
	return &providerCallFailure{cause: err}
}

func classifyProviderError(err error) error {
	if err == nil {
		return nil
	}
	// A decoder complaint is about the DATA, not the transport. Retrying re-reads
	// the same ledger and produces the same complaint forever.
	if errors.Is(err, chainxrpl.ErrInvalidObservation) ||
		errors.Is(err, chainxrpl.ErrInvalidConfiguration) {
		return permanentFailure("history_xrpl_malformed_observation", err)
	}
	var status *statusError
	if errors.As(err, &status) {
		if status.Code == http.StatusTooManyRequests || status.Code >= http.StatusInternalServerError {
			return retryableFailure("history_xrpl_provider_unavailable", err)
		}
		return permanentFailure("history_xrpl_provider_rejected", err)
	}
	var networkError net.Error
	if errors.As(err, &networkError) {
		return retryableFailure("history_xrpl_provider_unavailable", err)
	}
	message := strings.ToLower(err.Error())
	// A marker rejected by the backend that did not issue it (one load-balanced
	// URL is several backends) is retryable: another attempt may land on the node
	// that holds it. It is NOT silently dropped — dropping it would restart the
	// range and re-read pages, which is safe here only because the walk is
	// forward, but a durable marker nothing understands is a fault worth naming.
	if strings.Contains(message, "actmalformed") || strings.Contains(message, "invalidparams") ||
		strings.Contains(message, "malformed") || strings.Contains(message, "invalid") ||
		strings.Contains(message, "does not match") || strings.Contains(message, "boundary") ||
		strings.Contains(message, "unsupported") || strings.Contains(message, "canonical") ||
		strings.Contains(message, "not validated") {
		return permanentFailure("history_xrpl_malformed_observation", err)
	}
	if strings.Contains(message, "http 429") || strings.Contains(message, "http 5") ||
		strings.Contains(message, "connection reset") || strings.Contains(message, "timeout") ||
		strings.Contains(message, "temporary") || strings.Contains(message, "unavailable") ||
		strings.Contains(message, "lgrnotfound") || strings.Contains(message, "nonetwork") {
		return retryableFailure("history_xrpl_provider_unavailable", err)
	}
	// Default retryable. A node that failed in a way nothing here recognises is
	// far more often transient than permanently broken.
	return retryableFailure("history_xrpl_provider_unavailable", err)
}

// statusError lets an HTTP failure be classified without the classifier reading
// response bodies.
type statusError struct {
	Code int
	Err  error
}

func (e *statusError) Error() string { return e.Err.Error() }
func (e *statusError) Unwrap() error { return e.Err }

func retryableFailure(code string, cause error) error {
	return &historybackfill.SafeError{
		Code:          code,
		PublicMessage: "Wallet history synchronization is temporarily unavailable for this network.",
		Retryable:     true,
		Cause:         cause,
	}
}

func permanentFailure(code string, cause error) error {
	return &historybackfill.SafeError{
		Code:          code,
		PublicMessage: "Wallet history synchronization cannot verify this provider response.",
		Retryable:     false,
		Cause:         cause,
	}
}
