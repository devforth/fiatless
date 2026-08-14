package bitcoin

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"

	chainbitcoin "fiatless/internal/chainsync/bitcoin"
	"fiatless/internal/historybackfill"
	"fiatless/pkg/services/esplora"
)

// classifyAdapterError decides retryable versus permanent, once, at the boundary
// of the adapter.
//
// The distinction is not cosmetic: a retryable failure consumes an attempt and
// comes back, a permanent one writes a terminal `failed` state that a human has
// to clear. Guessing wrong in the safe-looking direction — calling everything
// retryable — means a wallet whose provider genuinely rejects it burns its whole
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
	// a provider fault nor a permanent one, and must not consume an attempt.
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var provider *providerCallFailure
	if errors.As(err, &provider) {
		return classifyProviderError(provider.Unwrap())
	}
	return permanentFailure("history_bitcoin_malformed_observation", err)
}

type providerCallFailure struct{ cause error }

func (e *providerCallFailure) Error() string {
	return "historical Bitcoin provider call failed: " + e.cause.Error()
}
func (e *providerCallFailure) Unwrap() error { return e.cause }

// providerCall marks an error as coming from the address index or the node, so
// the classifier can tell a transport problem from a malformed observation.
// Without the wrapper both look like "some error from inside FetchPage".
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
	// the same block and produces the same complaint forever.
	if errors.Is(err, chainbitcoin.ErrInvalidObservation) ||
		errors.Is(err, chainbitcoin.ErrInvalidConfiguration) {
		return permanentFailure("history_bitcoin_malformed_observation", err)
	}
	// A node without input prevouts cannot describe a spend at all: every debit
	// would be dropped and every fee wrong. It is an operational fault with one
	// fix — Bitcoin Core >= 25.0, unpruned over the scan range — so it is
	// permanent rather than something to retry against the same endpoint.
	if errors.Is(err, chainbitcoin.ErrPrevoutUnavailable) {
		return permanentFailure("history_bitcoin_prevouts_unavailable", err)
	}
	if errors.Is(err, esplora.ErrRateLimited) {
		return retryableFailure("history_bitcoin_provider_unavailable", err)
	}
	// A 404 from the address index means this address has no history the index
	// will admit to. That is a claim about coverage, not an empty wallet, and
	// treating it as "no history" would mark the wallet synchronised having read
	// nothing.
	if errors.Is(err, esplora.ErrNotFound) {
		return permanentFailure("history_bitcoin_provider_rejected", err)
	}
	var status *statusError
	if errors.As(err, &status) {
		if status.Code == http.StatusTooManyRequests || status.Code >= http.StatusInternalServerError {
			return retryableFailure("history_bitcoin_provider_unavailable", err)
		}
		return permanentFailure("history_bitcoin_provider_rejected", err)
	}
	var networkError net.Error
	if errors.As(err, &networkError) {
		return retryableFailure("history_bitcoin_provider_unavailable", err)
	}
	message := strings.ToLower(err.Error())
	if strings.Contains(message, "http 429") || strings.Contains(message, "http 5") ||
		strings.Contains(message, "connection reset") || strings.Contains(message, "timeout") ||
		strings.Contains(message, "temporary") || strings.Contains(message, "unavailable") {
		return retryableFailure("history_bitcoin_provider_unavailable", err)
	}
	if strings.Contains(message, "malformed") || strings.Contains(message, "invalid") ||
		strings.Contains(message, "does not match") || strings.Contains(message, "boundary") ||
		strings.Contains(message, "unsupported") || strings.Contains(message, "canonical") {
		return permanentFailure("history_bitcoin_malformed_observation", err)
	}
	// Default retryable. A provider that failed in a way nothing here recognises
	// is far more often transient than permanently broken.
	return retryableFailure("history_bitcoin_provider_unavailable", err)
}

// statusError lets an HTTP failure be classified without this package importing
// a client's internals.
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
