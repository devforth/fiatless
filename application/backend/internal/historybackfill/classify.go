package historybackfill

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net/http"

	"github.com/devforth/fiatless/application/backend/internal/httpclient"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

type Sentinel struct {
	Err       error
	Code      string
	Retryable bool
}

type StatusError struct {
	Code int
	Err  error
}

func (e *StatusError) Error() string       { return e.Err.Error() }
func (e *StatusError) Unwrap() error       { return e.Err }
func (e *StatusError) HTTPStatusCode() int { return e.Code }

func RetryableFailure(code string, cause error) error {
	return &SafeError{
		Code:          code,
		PublicMessage: "Wallet history synchronization is temporarily unavailable for this network.",
		Retryable:     true,
		Cause:         cause,
	}
}

// The provider cannot answer yet: the retry spends no attempt, so an outage of any length ends by itself.
func BackPressure(code string, cause error) *SafeError {
	return &SafeError{
		Code:          code,
		PublicMessage: "Wallet history synchronization is temporarily unavailable for this network.",
		Retryable:     true,
		BackPressure:  true,
		Cause:         cause,
	}
}

func PermanentFailure(code string, cause error) error {
	return &SafeError{
		Code:          code,
		PublicMessage: "Wallet history synchronization cannot verify this provider response.",
		Retryable:     false,
		Cause:         cause,
	}
}

// A job's assets are frozen with it, so a retry reads the same rows: permanent, naming the asset.
func AssetSnapshotRefused(prefix string, asset uuid.UUID, reason string) error {
	return &SafeError{
		Code: prefix + "_asset_snapshot_invalid",
		PublicMessage: fmt.Sprintf("Wallet history cannot read asset %s: %s. An operator must correct the asset, "+
			"then resume this wallet's history with fiatless history-resume.", asset, reason),
		Diagnostic: fmt.Sprintf("asset %s: %s", asset, reason),
	}
}

// Classify retries anything not proven permanent (SafeError, sentinel, provider 4xx): a wrong
// permanent verdict strands a funded wallet until an operator resumes it.
func Classify(ctx context.Context, prefix string, err error, sentinels ...Sentinel) error {
	if err == nil {
		return nil
	}
	if abandoned := AbandonedRead(ctx, err); abandoned != nil {
		return abandoned
	}
	if _, ok := errors.AsType[*SafeError](err); ok {
		return err
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	for _, sentinel := range sentinels {
		if errors.Is(err, sentinel.Err) {
			if sentinel.Retryable {
				return RetryableFailure(sentinel.Code, err)
			}
			return PermanentFailure(sentinel.Code, err)
		}
	}
	if errors.Is(err, httpclient.ErrStalled) {
		// Named here, not quoted: the error can carry a provider URL with its key.
		return &SafeError{Code: prefix + "_provider_unavailable", Retryable: true, Cause: err,
			PublicMessage: "Wallet history synchronization is temporarily unavailable for this network.",
			Diagnostic: "the provider stopped sending its answer midway and was cut off; if it repeats, check " +
				"the provider and the link to it"}
	}
	var status interface{ HTTPStatusCode() int }
	if errors.As(err, &status) {
		code := status.HTTPStatusCode()
		if code == http.StatusTooManyRequests || code >= http.StatusInternalServerError {
			return RetryableFailure(prefix+"_provider_unavailable", err)
		}
		return PermanentFailure(prefix+"_provider_rejected", err)
	}
	if databaseError(err) {
		return RetryableFailure(prefix+"_database_unavailable", err)
	}
	return RetryableFailure(prefix+"_provider_unavailable", err)
}

func databaseError(err error) bool {
	var pgErr *pgconn.PgError
	var connectErr *pgconn.ConnectError
	return errors.As(err, &pgErr) || errors.As(err, &connectErr) ||
		errors.Is(err, driver.ErrBadConn) || errors.Is(err, sql.ErrConnDone) ||
		errors.Is(err, sql.ErrTxDone) || errors.Is(err, gorm.ErrRecordNotFound)
}
