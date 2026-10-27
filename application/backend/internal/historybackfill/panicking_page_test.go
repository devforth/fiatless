package historybackfill

import (
	"context"
	"strings"
	"testing"
	"time"
)

// A page that panics every time records nothing and keeps its lease, so the job is claimed again and again, spending
// nothing: it must spend an attempt instead, so the budget ends it by name.
func TestAPanickingPageSpendsAnAttempt(t *testing.T) {
	t.Parallel()
	key := testKey("00000000-0000-0000-0000-000000000001", "provider", "stream")
	store := &fakeStore{}
	adapter := &fakeAdapter{key: key, fetchFn: func(context.Context, Job) (Page, error) {
		var block map[string]int
		block["height"]++ // a nil map: the adapter's own defect
		return Page{}, nil
	}}
	worker := newTestWorker(t, store, testConfig(), adapter)
	job := claimedJob(worker.Owner(), key)
	store.claimFn = func(context.Context, string, []AdapterKey, time.Duration) (*Job, error) { return &job, nil }
	var persisted *SafeError
	store.retryFn = func(_ context.Context, _ Job, failure SafeError, _ time.Duration) error {
		persisted = &failure
		return nil
	}
	var err error
	func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				t.Fatalf("RunOnce panicked (%v): the job keeps its lease, records nothing and is claimed again forever", recovered)
			}
		}()
		_, err = worker.RunOnce(context.Background())
	}()
	if persisted == nil || persisted.Code != "history_adapter_panicked" || persisted.BackPressure || !persisted.Retryable {
		t.Fatalf("persisted %#v, want an attempt-spending history_adapter_panicked retry", persisted)
	}
	if err == nil || !strings.Contains(err.Error(), "history_adapter_panicked") {
		t.Fatalf("RunOnce error %v, want it to name history_adapter_panicked", err)
	}
}
