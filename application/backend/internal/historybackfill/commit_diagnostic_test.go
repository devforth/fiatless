package historybackfill

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// TestACommitFailureReportsWhatCouldNotBeSaved.
//
// A provider's error may carry a credential, so the worker redacts every
// adapter failure to its code (TestAdapterFailureTransitionsAndRedaction).
// A page COMMIT failure is different: the error comes from our own writer and
// database, never from a provider, and redacting it leaves an operator with
// "history_page_commit_failed" seven times in a row and no way to learn what
// could not be saved -- which is exactly what Nile showed on 2026-09-14. The
// diagnostic rides on the returned error, where the task log is, built from
// the refusal's structured facts and never its text (a database error can
// echo the connection string); the persisted failure stays redacted as before.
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
