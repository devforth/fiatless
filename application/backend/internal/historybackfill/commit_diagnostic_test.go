package historybackfill

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// Unlike an adapter failure, a commit failure names its SQLSTATE and constraint, but never its text.
func TestACommitFailureReportsWhatCouldNotBeSaved(t *testing.T) {
	t.Parallel()
	key := testKey("00000000-0000-0000-0000-000000000001", "provider", "stream")
	store := &fakeStore{}
	payload := &struct{ Value string }{Value: "canonical-batch"}
	adapter := &fakeAdapter{key: key, fetchFn: func(context.Context, Job) (Page, error) {
		return Page{OpaqueCursor: json.RawMessage(`{"page":1}`), Payload: payload}, nil
	}}
	worker := newTestWorker(t, store, testConfig(), adapter)
	job := claimedJob(worker.Owner(), key)
	store.claimFn = func(context.Context, string, []AdapterKey, time.Duration) (*Job, error) { return &job, nil }
	store.commitFn = func(context.Context, Job, Page) error {
		return fmt.Errorf("insert chain effect: %w", &pgconn.PgError{
			Code: "23514", ConstraintName: "ck_chain_effects_amount", TableName: "chain_effects",
			Message: "new row violates check constraint; DSN postgres://user:hunter2@db/fiatless",
		})
	}
	var persisted *SafeError
	store.retryFn = func(_ context.Context, _ Job, failure SafeError, _ time.Duration) error {
		persisted = &failure
		return nil
	}
	handled, err := worker.RunOnce(context.Background())
	if !handled || err == nil {
		t.Fatalf("RunOnce = (%v, %v), want a handled failure", handled, err)
	}
	message := err.Error()
	if !strings.Contains(message, "history_page_commit_failed") || !strings.Contains(message, "23514") ||
		!strings.Contains(message, "ck_chain_effects_amount") || !strings.Contains(message, "chain_effects") {
		t.Fatalf("worker error = %q, want the code AND the fence that refused", err)
	}
	if strings.Contains(message, "hunter2") || strings.Contains(message, "violates") {
		t.Fatalf("worker error quoted the database error's text: %q", err)
	}
	if persisted == nil || persisted.Code != "history_page_commit_failed" || persisted.Cause != nil {
		t.Fatalf("persisted failure = %#v, want the redacted code only", persisted)
	}
}

// DES-133: a failure joined with another, such as a commit and its rollback, names its first member's type.
func TestAJoinedCommitFailureNamesItsFirstMembersType(t *testing.T) {
	t.Parallel()
	joined := fmt.Errorf("commit history page: %w", errors.Join(
		fmt.Errorf("write: %w", &net.AddrError{Err: "hunter2", Addr: "db"}), errors.New("rollback")))
	if got := safeCommitDiagnostic(joined); got != "*net.AddrError" {
		t.Fatalf("the diagnostic reads %q, want the first member's type", got)
	}
}
