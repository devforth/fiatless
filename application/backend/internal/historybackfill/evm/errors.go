package evm

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"

	"fiatless/internal/chainsync/evm"
	"fiatless/internal/historybackfill"
	"fiatless/pkg/services/etherscan"
)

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
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var provider *providerCallFailure
	if errors.As(err, &provider) {
		return classifyProviderError("history_evm_provider_unavailable", provider.Unwrap())
	}
	return permanentFailure("history_evm_malformed_observation", err)
}

type providerCallFailure struct{ cause error }

func (e *providerCallFailure) Error() string {
	return "historical EVM provider call failed: " + e.cause.Error()
}
func (e *providerCallFailure) Unwrap() error { return e.cause }

func providerCall(err error) error {
	if err == nil {
		return nil
	}
	return &providerCallFailure{cause: err}
}

func classifyProviderError(fallbackCode string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, etherscan.ErrRateLimited) {
		return retryableFailure("history_evm_rate_limited", err)
	}
	if errors.Is(err, etherscan.ErrInvalidAPIKey) {
		return permanentFailure("history_evm_credentials_invalid", err)
	}
	if errors.Is(err, etherscan.ErrUnsupportedChain) {
		return permanentFailure("history_evm_chain_unsupported", err)
	}
	if errors.Is(err, etherscan.ErrProxyResultNotFound) {
		return permanentFailure("history_evm_identity_unproven", err)
	}
	if errors.Is(err, evm.ErrInvalidObservation) || errors.Is(err, evm.ErrInvalidConfiguration) {
		return permanentFailure("history_evm_malformed_observation", err)
	}
	var status *etherscan.HTTPStatusError
	if errors.As(err, &status) {
		if status.StatusCode == http.StatusTooManyRequests || status.StatusCode >= http.StatusInternalServerError {
			return retryableFailure("history_evm_provider_unavailable", err)
		}
		return permanentFailure("history_evm_provider_rejected", err)
	}
	var networkError net.Error
	if errors.As(err, &networkError) {
		return retryableFailure("history_evm_provider_unavailable", err)
	}
	message := strings.ToLower(err.Error())
	if strings.Contains(message, "http 429") || strings.Contains(message, "http 5") ||
		strings.Contains(message, "connection reset") || strings.Contains(message, "temporary") {
		return retryableFailure("history_evm_provider_unavailable", err)
	}
	if strings.Contains(message, "malformed") || strings.Contains(message, "invalid") ||
		strings.Contains(message, "does not match") || strings.Contains(message, "outside frozen boundary") ||
		strings.Contains(message, "conflict") || strings.Contains(message, "absent from") ||
		strings.Contains(message, "unsupported") || strings.Contains(message, "exceeds") ||
		strings.Contains(message, "canonical") {
		return permanentFailure("history_evm_malformed_observation", err)
	}
	return retryableFailure(fallbackCode, err)
}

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
