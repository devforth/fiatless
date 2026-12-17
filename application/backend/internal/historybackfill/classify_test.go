package historybackfill

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/httpclient"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestClassifyNeverMarksAnUnprovenFailurePermanent(t *testing.T) {
	t.Parallel()
	proven := errors.New("provider cannot serve this window")
	sentinels := []Sentinel{
		{Err: proven, Code: "history_test_window_unservable"},
		{Err: driver.ErrSkip, Code: "history_test_skipped", Retryable: true},
	}
	tests := []struct {
		name      string
		err       error
		code      string
		retryable bool
	}{
		{
			name: "postgres error wrapped by the loader",
			err: fmt.Errorf("load history asset snapshot: %w", &pgconn.PgError{
				Code: "57P01", Message: "terminating connection due to administrator command",
			}),
			code: "history_test_database_unavailable", retryable: true,
		},
		{
			name: "driver connection dropped",
			err:  driver.ErrBadConn, code: "history_test_database_unavailable", retryable: true,
		},
		{
			name: "unknown error is retryable, never permanent",
			err:  errors.New("rpc URL https://user:super-secret@node.example/v1 refused"),
			code: "history_test_provider_unavailable", retryable: true,
		},
		{
			name: "text that merely sounds permanent is still unknown",
			err:  errors.New("invalid input syntax for type uuid: malformed"),
			code: "history_test_provider_unavailable", retryable: true,
		},
		{
			name: "server error status",
			err:  &StatusError{Code: 503, Err: errors.New("http 503")},
			code: "history_test_provider_unavailable", retryable: true,
		},
		{
			name: "rate limit status",
			err:  &StatusError{Code: 429, Err: errors.New("http 429")},
			code: "history_test_provider_unavailable", retryable: true,
		},
		{
			name: "client error status is the provider refusing the request",
			err:  &StatusError{Code: 400, Err: errors.New("http 400")},
			code: "history_test_provider_rejected", retryable: false,
		},
		{
			name: "permanent sentinel, wrapped",
			err:  fmt.Errorf("account_tx: %w", proven),
			code: "history_test_window_unservable", retryable: false,
		},
		{
			name: "retryable sentinel",
			err:  driver.ErrSkip, code: "history_test_skipped", retryable: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			classified := Classify(context.Background(), "history_test", test.err, sentinels...)
			var safe *SafeError
			if !errors.As(classified, &safe) {
				t.Fatalf("Classify(%v) = %v, want a SafeError", test.err, classified)
			}
			if safe.Code != test.code || safe.Retryable != test.retryable {
				t.Fatalf("Classify(%v) = code %q retryable %v, want %q retryable %v",
					test.err, safe.Code, safe.Retryable, test.code, test.retryable)
			}
			if strings.Contains(safe.PublicMessage, "secret") || strings.Contains(safe.PublicMessage, "://") {
				t.Fatalf("public message leaked the cause: %q", safe.PublicMessage)
			}
			if !errors.Is(classified, test.err) {
				t.Fatalf("Classify(%v) severed the cause chain: %v", test.err, classified)
			}
		})
	}
}

// A provider that went silent midway is an outage the operator can see by name, never by its URL.
func TestAStalledReadIsRetriedAndNamedWithoutItsURL(t *testing.T) {
	t.Parallel()
	stalled := fmt.Errorf(`call XRPL account_tx: Post "https://node.example/key-secret": %w for 30s`, httpclient.ErrStalled)
	var safe *SafeError
	if !errors.As(Classify(context.Background(), "history_test", stalled), &safe) ||
		safe.Code != "history_test_provider_unavailable" || !safe.Retryable ||
		!strings.Contains(internalFailureText(*safe), "stopped sending its answer midway") ||
		strings.Contains(internalFailureText(*safe), "secret") {
		t.Fatalf("a stalled read = %+v, want a retryable provider_unavailable naming the stall, not the URL", safe)
	}
}

func TestClassifyLeavesCancellationAndDecidedFailuresAlone(t *testing.T) {
	t.Parallel()
	if got := Classify(context.Background(), "history_test", nil); got != nil {
		t.Fatalf("Classify(nil) = %v", got)
	}
	decided := PermanentFailure("history_test_boundary_invalid", errors.New("no position"))
	if got := Classify(context.Background(), "history_test", decided); got != decided {
		t.Fatalf("a decided failure was rewritten: %v", got)
	}
	for _, cancellation := range []error{context.Canceled, context.DeadlineExceeded} {
		got := Classify(context.Background(), "history_test", fmt.Errorf("call: %w", cancellation))
		var safe *SafeError
		if errors.As(got, &safe) || !errors.Is(got, cancellation) {
			t.Fatalf("cancellation %v was classified as %v", cancellation, got)
		}
	}
	// A body truncated by our own shutdown must surface as the cancellation, or every deploy costs an attempt.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	got := Classify(ctx, "history_test", errors.New("unexpected end of JSON input"))
	if !errors.Is(got, context.Canceled) {
		t.Fatalf("an abandoned read was classified as %v, want the cancellation", got)
	}
}
