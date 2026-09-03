package historybackfill

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

// Sentinel is a proven condition: an error matching Err (errors.Is) is
// classified with Code and Retryable before any generic arm runs.
type Sentinel struct {
	Err       error
	Code      string
	Retryable bool
}

// StatusError is a provider HTTP failure classified by status code alone, so
// the classifier never reads a response body.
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

func PermanentFailure(code string, cause error) error {
	return &SafeError{
		Code:          code,
		PublicMessage: "Wallet history synchronization cannot verify this provider response.",
		Retryable:     false,
		Cause:         cause,
	}
}

// Classify decides retryable versus permanent once, at the boundary of an
// adapter. prefix is the family's code namespace, e.g. "history_tron".
//
// The only permanent arms are a SafeError the adapter already minted, a
// sentinel the family named, and a 4xx from the provider. Everything else —
// transport, database, an error nothing recognises — is retried against the
// job's attempt budget: a wrong permanent verdict strands a funded wallet at
// history_sync_status='failed' until an operator resumes it, while a wrong
// retryable one costs max_attempts deliveries and lands in the same state.
func Classify(ctx context.Context, prefix string, err error, sentinels ...Sentinel) error {
	if err == nil {
		return nil
	}
	if abandoned := AbandonedRead(ctx, err); abandoned != nil {
		return abandoned
	}
	var safe *SafeError
	if errors.As(err, &safe) {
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
