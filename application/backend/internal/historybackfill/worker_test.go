package historybackfill

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"fiatless/internal/chainsync/canonical"

	"github.com/google/uuid"
)

type fakeAdapter struct {
	key     AdapterKey
	fetchFn func(context.Context, Job) (Page, error)
}

func (a *fakeAdapter) Key() AdapterKey { return a.key }

func (a *fakeAdapter) FetchPage(ctx context.Context, job Job) (Page, error) {
	if a.fetchFn == nil {
		return Page{}, errors.New("unexpected page fetch")
	}
	return a.fetchFn(ctx, job)
}

type fakeStore struct {
	mu sync.Mutex

	calls       []string
	claimedKeys []AdapterKey
	heartbeats  int

	finalizeFn  func(context.Context, []AdapterKey) (bool, error)
	claimFn     func(context.Context, string, []AdapterKey, time.Duration) (*Job, error)
	heartbeatFn func(context.Context, Job, time.Duration) error
	commitFn    func(context.Context, Job, Page) error
	yieldFn     func(context.Context, Job) error
	completeFn  func(context.Context, Job) error
	retryFn     func(context.Context, Job, SafeError, time.Duration) error
	failFn      func(context.Context, Job, SafeError) error
	exhaustFn   func(context.Context, Job, SafeError) error
}

func (s *fakeStore) record(call string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, call)
}

func (s *fakeStore) snapshotCalls() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.calls...)
}

func (s *fakeStore) FinalizeExhausted(ctx context.Context, keys []AdapterKey) (bool, error) {
	s.record("finalize")
	if s.finalizeFn != nil {
		return s.finalizeFn(ctx, append([]AdapterKey(nil), keys...))
	}
	return false, nil
}

func (s *fakeStore) Claim(ctx context.Context, owner string, keys []AdapterKey, lease time.Duration) (*Job, error) {
	s.record("claim")
	s.mu.Lock()
	s.claimedKeys = append([]AdapterKey(nil), keys...)
	s.mu.Unlock()
	if s.claimFn != nil {
		return s.claimFn(ctx, owner, append([]AdapterKey(nil), keys...), lease)
	}
	return nil, ErrNoJob
}

func (s *fakeStore) Heartbeat(ctx context.Context, job Job, lease time.Duration) error {
	s.record("heartbeat")
	s.mu.Lock()
	s.heartbeats++
	s.mu.Unlock()
	if s.heartbeatFn != nil {
		return s.heartbeatFn(ctx, job, lease)
	}
	return nil
}

func (s *fakeStore) CommitPage(ctx context.Context, job Job, page Page) error {
	s.record("commit")
	if s.commitFn != nil {
		return s.commitFn(ctx, job, page)
	}
	return nil
}

func (s *fakeStore) Yield(ctx context.Context, job Job) error {
	s.record("yield")
	if s.yieldFn != nil {
		return s.yieldFn(ctx, job)
	}
	return nil
}

func (s *fakeStore) Complete(ctx context.Context, job Job) error {
	s.record("complete")
	if s.completeFn != nil {
		return s.completeFn(ctx, job)
	}
	return nil
}

func (s *fakeStore) Retry(ctx context.Context, job Job, failure SafeError, delay time.Duration) error {
	s.record("retry")
	if s.retryFn != nil {
		return s.retryFn(ctx, job, failure, delay)
	}
	return nil
}

func (s *fakeStore) Fail(ctx context.Context, job Job, failure SafeError) error {
	s.record("fail")
	if s.failFn != nil {
		return s.failFn(ctx, job, failure)
	}
	return nil
}

func (s *fakeStore) Exhaust(ctx context.Context, job Job, failure SafeError) error {
	s.record("exhaust")
	if s.exhaustFn != nil {
		return s.exhaustFn(ctx, job, failure)
	}
	return nil
}

func testKey(id string, provider, stream string) AdapterKey {
	return AdapterKey{BlockchainID: uuid.MustParse(id), Provider: provider, Stream: stream}
}

func testConfig() Config {
	config := DefaultConfig()
	config.WorkerID = "history-worker:test"
	config.LeaseDuration = 200 * time.Millisecond
	config.HeartbeatPeriod = 20 * time.Millisecond
	config.AttemptTimeout = time.Second
	config.ShutdownBudget = 20 * time.Millisecond
	return config
}

func newTestWorker(t *testing.T, store Store, config Config, adapters ...Adapter) *Worker {
	t.Helper()
	registry, err := NewRegistry(adapters...)
	if err != nil {
		t.Fatalf("new registry: %v", err)
	}
	worker, err := NewWorker(store, registry, config)
	if err != nil {
		t.Fatalf("new worker: %v", err)
	}
	return worker
}

func claimedJob(owner string, key AdapterKey) Job {
	now := time.Now().UTC()
	return Job{
		ID: uuid.New(), DepositWalletID: uuid.New(), WalletID: uuid.New(), BlockchainID: key.BlockchainID,
		Address: "0x1111111111111111111111111111111111111111", Provider: key.Provider, Stream: key.Stream,
		Generation: 1, FrozenUpperBoundary: Boundary(`{"block":100}`), OpaqueCursor: json.RawMessage(`{"page":0}`),
		AllowlistRevision: 1, MaxAttempts: 5, LeaseOwner: owner,
		LeaseAcquiredAt: now, LeaseExpiresAt: now.Add(time.Minute), CreatedAt: now.Add(-time.Hour),
	}
}

func TestRegistryUsesExactImmutableCapabilityKeys(t *testing.T) {
	t.Parallel()
	first := testKey("00000000-0000-0000-0000-000000000002", "etherscan-v2", "erc20")
	second := testKey("00000000-0000-0000-0000-000000000001", "etherscan-v2", "native")
	firstAdapter := &fakeAdapter{key: first}
	secondAdapter := &fakeAdapter{key: second}
	registry, err := NewRegistry(firstAdapter, secondAdapter)
	if err != nil {
		t.Fatalf("new registry: %v", err)
	}

	keys := registry.Keys()
	if len(keys) != 2 || keys[0] != second || keys[1] != first {
		t.Fatalf("sorted keys = %#v, want [%v %v]", keys, second, first)
	}
	keys[0].Provider = "mutated"
	if registry.Keys()[0] != second {
		t.Fatal("returned key slice mutated the registry")
	}
	if got, ok := registry.Adapter(first); !ok || got != firstAdapter {
		t.Fatal("exact adapter key did not resolve")
	}
	caseChanged := first
	caseChanged.Provider = "Etherscan-v2"
	if _, ok := registry.Adapter(caseChanged); ok {
		t.Fatal("case-changed provider resolved an exact capability")
	}
	if _, err := NewRegistry(firstAdapter, &fakeAdapter{key: first}); err == nil {
		t.Fatal("duplicate adapter key was accepted")
	}
	var nilAdapter *fakeAdapter
	if _, err := NewRegistry(nilAdapter); err == nil {
		t.Fatal("typed nil adapter was accepted")
	}
	invalid := first
	invalid.Stream = " erc20"
	if _, err := NewRegistry(&fakeAdapter{key: invalid}); err == nil {
		t.Fatal("noncanonical adapter key was accepted")
	}
}

func TestWorkerConstructorRejectsNilDependencies(t *testing.T) {
	t.Parallel()
	registry, err := NewRegistry()
	if err != nil {
		t.Fatalf("empty registry: %v", err)
	}
	var nilStore *fakeStore
	if _, err := NewWorker(nilStore, registry, testConfig()); err == nil {
		t.Fatal("typed nil store was accepted")
	}
	if _, err := NewWorker(&fakeStore{}, nil, testConfig()); err == nil {
		t.Fatal("nil registry was accepted")
	}
}

func TestConfigValidationAndRetryDelay(t *testing.T) {
	t.Parallel()
	config := DefaultConfig()
	if err := config.Validate(); err != nil {
		t.Fatalf("default config: %v", err)
	}
	invalid := config
	invalid.HeartbeatPeriod = invalid.LeaseDuration
	if err := invalid.Validate(); err == nil {
		t.Fatal("heartbeat equal to lease was accepted")
	}

	// Each value is legal alone; only the heartbeat + shutdown sum can let the lease lapse mid-write.
	margin := DefaultConfig()
	margin.HeartbeatPeriod = margin.LeaseDuration - margin.ShutdownBudget
	if err := margin.Validate(); err == nil {
		t.Fatalf("heartbeat %s + shutdown %s = lease %s was accepted, so the lease "+
			"can expire while an attempt is still recording its outcome",
			margin.HeartbeatPeriod, margin.ShutdownBudget, margin.LeaseDuration)
	}
	// One nanosecond of margin suffices: the guard bounds the sum, not a ratio.
	margin.HeartbeatPeriod -= time.Nanosecond
	if err := margin.Validate(); err != nil {
		t.Fatalf("a lease that outlasts heartbeat + shutdown by 1ns was refused: %v", err)
	}

	key := testKey("00000000-0000-0000-0000-000000000001", "provider", "stream")
	worker := newTestWorker(t, &fakeStore{}, testConfig(), &fakeAdapter{key: key})
	if got := worker.RetryDelay(1); got != DefaultRetryBaseDelay {
		t.Fatalf("first retry delay = %v, want %v", got, DefaultRetryBaseDelay)
	}
	if got := worker.RetryDelay(100); got != DefaultRetryMaximumDelay {
		t.Fatalf("capped retry delay = %v, want %v", got, DefaultRetryMaximumDelay)
	}
}

func TestRunOnceUsesExactKeysAndLeavesUnsupportedRowsUnclaimed(t *testing.T) {
	t.Parallel()
	key := testKey("00000000-0000-0000-0000-000000000001", "etherscan-v2", "native")
	store := &fakeStore{}
	worker := newTestWorker(t, store, testConfig(), &fakeAdapter{key: key})

	handled, err := worker.RunOnce(context.Background())
	if err != nil || handled {
		t.Fatalf("empty RunOnce = (%v, %v), want (false, nil)", handled, err)
	}
	store.mu.Lock()
	claimed := append([]AdapterKey(nil), store.claimedKeys...)
	store.mu.Unlock()
	if len(claimed) != 1 || claimed[0] != key {
		t.Fatalf("claim keys = %#v, want only exact key %#v", claimed, key)
	}
	if calls := store.snapshotCalls(); fmt.Sprint(calls) != "[finalize claim]" {
		t.Fatalf("empty queue calls = %v", calls)
	}
}

func TestRunOnceFinalizesExhaustedBeforeClaim(t *testing.T) {
	t.Parallel()
	key := testKey("00000000-0000-0000-0000-000000000001", "provider", "stream")
	store := &fakeStore{finalizeFn: func(context.Context, []AdapterKey) (bool, error) { return true, nil }}
	worker := newTestWorker(t, store, testConfig(), &fakeAdapter{key: key})
	handled, err := worker.RunOnce(context.Background())
	if err != nil || !handled {
		t.Fatalf("finalize RunOnce = (%v, %v), want (true, nil)", handled, err)
	}
	if calls := store.snapshotCalls(); fmt.Sprint(calls) != "[finalize]" {
		t.Fatalf("finalize calls = %v, claim must not run", calls)
	}
}

func TestUnsupportedClaimIsFailClosedWithoutMutation(t *testing.T) {
	t.Parallel()
	registered := testKey("00000000-0000-0000-0000-000000000001", "provider", "stream")
	unsupported := registered
	unsupported.Stream = "other-stream"
	store := &fakeStore{}
	worker := newTestWorker(t, store, testConfig(), &fakeAdapter{key: registered})
	job := claimedJob(worker.Owner(), unsupported)
	store.claimFn = func(context.Context, string, []AdapterKey, time.Duration) (*Job, error) { return &job, nil }

	handled, err := worker.RunOnce(context.Background())
	if !handled || !errors.Is(err, ErrAdapterUnavailable) {
		t.Fatalf("unsupported RunOnce = (%v, %v), want handled adapter-unavailable", handled, err)
	}
	for _, call := range store.snapshotCalls() {
		switch call {
		case "commit", "yield", "complete", "retry", "fail", "exhaust":
			t.Fatalf("unsupported claimed job was mutated through %q", call)
		}
	}
}

func TestRunOnceUsesFrozenBoundaryCommitsPageAndYields(t *testing.T) {
	t.Parallel()
	key := testKey("00000000-0000-0000-0000-000000000001", "provider", "stream")
	payload := &struct{ Value string }{Value: "canonical-batch"}
	store := &fakeStore{}
	adapter := &fakeAdapter{key: key}
	worker := newTestWorker(t, store, testConfig(), adapter)
	job := claimedJob(worker.Owner(), key)
	job.AttemptCount = 4
	store.claimFn = func(context.Context, string, []AdapterKey, time.Duration) (*Job, error) { return &job, nil }

	boundary := job.FrozenUpperBoundary.clone()
	adapter.fetchFn = func(_ context.Context, got Job) (Page, error) {
		if string(got.FrozenUpperBoundary) != string(boundary) {
			t.Fatalf("fetch boundary = %s, want %s", got.FrozenUpperBoundary, boundary)
		}
		return Page{OpaqueCursor: json.RawMessage(`{"page":1}`), Payload: payload}, nil
	}
	store.commitFn = func(_ context.Context, got Job, page Page) error {
		if got.AttemptCount != 4 || page.Payload != payload || page.Done {
			t.Fatalf("commit page/job = %#v / failures %d", page, got.AttemptCount)
		}
		return nil
	}
	store.yieldFn = func(_ context.Context, got Job) error {
		if got.AttemptCount != 0 {
			t.Fatalf("yield failure count = %d, want reset to zero", got.AttemptCount)
		}
		if string(got.OpaqueCursor) != `{"page":1}` {
			t.Fatalf("yield cursor = %s", got.OpaqueCursor)
		}
		return nil
	}

	handled, err := worker.RunOnce(context.Background())
	if err != nil || !handled {
		t.Fatalf("RunOnce = (%v, %v), want (true, nil)", handled, err)
	}
	want := "[finalize claim commit yield]"
	if calls := fmt.Sprint(store.snapshotCalls()); calls != want {
		t.Fatalf("calls = %s, want %s", calls, want)
	}
}

func TestFinalPageCommitsBeforeCompletion(t *testing.T) {
	t.Parallel()
	key := testKey("00000000-0000-0000-0000-000000000001", "provider", "stream")
	store := &fakeStore{}
	adapter := &fakeAdapter{key: key, fetchFn: func(context.Context, Job) (Page, error) {
		return Page{OpaqueCursor: json.RawMessage(`{"done":true}`), Done: true}, nil
	}}
	worker := newTestWorker(t, store, testConfig(), adapter)
	job := claimedJob(worker.Owner(), key)
	store.claimFn = func(context.Context, string, []AdapterKey, time.Duration) (*Job, error) { return &job, nil }
	store.completeFn = func(_ context.Context, got Job) error {
		if got.AttemptCount != 0 || string(got.OpaqueCursor) != `{"done":true}` {
			t.Fatalf("completed job did not carry committed progress: %#v", got)
		}
		return nil
	}

	handled, err := worker.RunOnce(context.Background())
	if err != nil || !handled {
		t.Fatalf("RunOnce = (%v, %v)", handled, err)
	}
	want := "[finalize claim commit complete]"
	if calls := fmt.Sprint(store.snapshotCalls()); calls != want {
		t.Fatalf("calls = %s, want %s", calls, want)
	}
}

func TestSuccessfulPagesAllowMoreDeliveriesThanFailureBudget(t *testing.T) {
	t.Parallel()
	key := testKey("00000000-0000-0000-0000-000000000001", "provider", "stream")
	store := &fakeStore{}
	adapter := &fakeAdapter{key: key}
	worker := newTestWorker(t, store, testConfig(), adapter)
	stateCursor := 0
	completed := false
	store.claimFn = func(_ context.Context, owner string, _ []AdapterKey, _ time.Duration) (*Job, error) {
		if completed {
			return nil, ErrNoJob
		}
		job := claimedJob(owner, key)
		job.MaxAttempts = 1
		job.OpaqueCursor = json.RawMessage(fmt.Sprintf(`{"page":%d}`, stateCursor))
		return &job, nil
	}
	adapter.fetchFn = func(_ context.Context, job Job) (Page, error) {
		var cursor struct {
			Page int `json:"page"`
		}
		if err := json.Unmarshal(job.OpaqueCursor, &cursor); err != nil {
			return Page{}, err
		}
		next := cursor.Page + 1
		return Page{OpaqueCursor: json.RawMessage(fmt.Sprintf(`{"page":%d}`, next)), Done: next == 4}, nil
	}
	store.commitFn = func(_ context.Context, job Job, page Page) error {
		if job.AttemptCount != 0 {
			t.Fatalf("successful delivery started with %d failures", job.AttemptCount)
		}
		var cursor struct {
			Page int `json:"page"`
		}
		if err := json.Unmarshal(page.OpaqueCursor, &cursor); err != nil {
			return err
		}
		stateCursor = cursor.Page
		return nil
	}
	store.completeFn = func(context.Context, Job) error { completed = true; return nil }

	for delivery := 1; delivery <= 4; delivery++ {
		handled, err := worker.RunOnce(context.Background())
		if err != nil || !handled {
			t.Fatalf("delivery %d = (%v, %v)", delivery, handled, err)
		}
	}
	if !completed || stateCursor != 4 {
		t.Fatalf("completed/cursor = %v/%d, want true/4", completed, stateCursor)
	}
	for _, call := range store.snapshotCalls() {
		if call == "retry" || call == "fail" || call == "exhaust" {
			t.Fatalf("successful paginated delivery consumed failure budget through %q", call)
		}
	}
}

func TestHeartbeatKeepsLongAdapterCallLeased(t *testing.T) {
	t.Parallel()
	key := testKey("00000000-0000-0000-0000-000000000001", "provider", "stream")
	heartbeatSeen := make(chan struct{})
	var once sync.Once
	store := &fakeStore{heartbeatFn: func(context.Context, Job, time.Duration) error {
		once.Do(func() { close(heartbeatSeen) })
		return nil
	}}
	adapter := &fakeAdapter{key: key, fetchFn: func(ctx context.Context, _ Job) (Page, error) {
		select {
		case <-heartbeatSeen:
			return Page{OpaqueCursor: json.RawMessage(`{"done":true}`), Done: true}, nil
		case <-ctx.Done():
			return Page{}, ctx.Err()
		}
	}}
	config := testConfig()
	config.HeartbeatPeriod = 2 * time.Millisecond
	worker := newTestWorker(t, store, config, adapter)
	job := claimedJob(worker.Owner(), key)
	store.claimFn = func(context.Context, string, []AdapterKey, time.Duration) (*Job, error) { return &job, nil }

	handled, err := worker.RunOnce(context.Background())
	if err != nil || !handled {
		t.Fatalf("heartbeat RunOnce = (%v, %v)", handled, err)
	}
	store.mu.Lock()
	heartbeats := store.heartbeats
	store.mu.Unlock()
	if heartbeats < 1 {
		t.Fatal("long adapter call received no heartbeat")
	}
}

func TestHeartbeatLeaseLossCancelsAdapterWithoutMutation(t *testing.T) {
	t.Parallel()
	key := testKey("00000000-0000-0000-0000-000000000001", "provider", "stream")
	adapterCancelled := make(chan struct{})
	store := &fakeStore{heartbeatFn: func(context.Context, Job, time.Duration) error { return ErrLeaseLost }}
	adapter := &fakeAdapter{key: key, fetchFn: func(ctx context.Context, _ Job) (Page, error) {
		<-ctx.Done()
		close(adapterCancelled)
		return Page{}, ctx.Err()
	}}
	config := testConfig()
	config.HeartbeatPeriod = 2 * time.Millisecond
	worker := newTestWorker(t, store, config, adapter)
	job := claimedJob(worker.Owner(), key)
	store.claimFn = func(context.Context, string, []AdapterKey, time.Duration) (*Job, error) { return &job, nil }

	handled, err := worker.RunOnce(context.Background())
	if !handled || !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("lease-loss RunOnce = (%v, %v)", handled, err)
	}
	select {
	case <-adapterCancelled:
	default:
		t.Fatal("lease loss did not cancel the adapter")
	}
	assertNoTerminalMutation(t, store)
}

func TestCommitLeaseLossStopsBeforeYield(t *testing.T) {
	t.Parallel()
	key := testKey("00000000-0000-0000-0000-000000000001", "provider", "stream")
	store := &fakeStore{commitFn: func(context.Context, Job, Page) error { return ErrLeaseLost }}
	adapter := &fakeAdapter{key: key, fetchFn: func(context.Context, Job) (Page, error) {
		return Page{OpaqueCursor: json.RawMessage(`{"page":1}`)}, nil
	}}
	worker := newTestWorker(t, store, testConfig(), adapter)
	job := claimedJob(worker.Owner(), key)
	store.claimFn = func(context.Context, string, []AdapterKey, time.Duration) (*Job, error) { return &job, nil }

	handled, err := worker.RunOnce(context.Background())
	if !handled || !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("commit lease-loss RunOnce = (%v, %v)", handled, err)
	}
	for _, call := range store.snapshotCalls() {
		if call == "yield" || call == "complete" || call == "retry" || call == "fail" || call == "exhaust" {
			t.Fatalf("post-lease-loss mutation %q was attempted", call)
		}
	}
}

func TestCommitFailureTransitionsAreBoundedAndDeterministic(t *testing.T) {
	t.Parallel()
	key := testKey("00000000-0000-0000-0000-000000000001", "provider", "stream")
	tests := []struct {
		name      string
		commitErr error
		wantCall  string
		wantCode  string
	}{
		{
			name: "canonical content conflict",
			commitErr: &canonical.ContentConflictError{
				BlockchainID: key.BlockchainID,
				EventKey:     "secret-event-key",
				Reason:       "secret-conflicting-provider-payload",
			},
			wantCall: "fail",
			wantCode: "history_canonical_content_conflict",
		},
		{
			name: "conflict evidence persistence failure",
			commitErr: &pageRollbackHandlerError{
				commitErr: &canonical.ContentConflictError{
					BlockchainID: key.BlockchainID,
					EventKey:     "secret-event-key",
					Reason:       "secret-conflicting-provider-payload",
				},
				handlerErr: errors.New("database URL contained secret material"),
			},
			wantCall: "retry",
			wantCode: "history_page_rollback_evidence_failed",
		},
		{
			name:      "invalid canonical batch",
			commitErr: fmt.Errorf("provider response contained secret material: %w", canonical.ErrInvalidBatch),
			wantCall:  "fail",
			wantCode:  "history_page_commit_rejected",
		},
		{
			name:      "invalid page",
			commitErr: fmt.Errorf("provider response contained secret material: %w", ErrInvalidPage),
			wantCall:  "fail",
			wantCode:  "history_page_commit_rejected",
		},
		{
			name:      "transient persistence failure",
			commitErr: errors.New("database URL contained secret material"),
			wantCall:  "retry",
			wantCode:  "history_page_commit_failed",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			store := &fakeStore{commitFn: func(context.Context, Job, Page) error {
				return test.commitErr
			}}
			adapter := &fakeAdapter{key: key, fetchFn: func(context.Context, Job) (Page, error) {
				return Page{OpaqueCursor: json.RawMessage(`{"page":1}`)}, nil
			}}
			worker := newTestWorker(t, store, testConfig(), adapter)
			job := claimedJob(worker.Owner(), key)
			store.claimFn = func(context.Context, string, []AdapterKey, time.Duration) (*Job, error) {
				return &job, nil
			}
			assertFailure := func(_ context.Context, _ Job, failure SafeError) error {
				if failure.Code != test.wantCode || failure.Retryable != (test.wantCall == "retry") {
					t.Fatalf("commit failure = %#v, want code %q via %s", failure, test.wantCode, test.wantCall)
				}
				if failure.Cause != nil || strings.Contains(failure.PublicMessage, "secret") {
					t.Fatalf("persisted commit failure was not redacted: %#v", failure)
				}
				return nil
			}
			store.failFn = assertFailure
			store.retryFn = func(ctx context.Context, job Job, failure SafeError, delay time.Duration) error {
				if delay <= 0 {
					t.Fatal("commit retry delay is not positive")
				}
				return assertFailure(ctx, job, failure)
			}

			handled, err := worker.RunOnce(context.Background())
			if !handled || err == nil || strings.Contains(err.Error(), "secret") {
				t.Fatalf("commit failure RunOnce = (%v, %v)", handled, err)
			}
			calls := store.snapshotCalls()
			if calls[len(calls)-1] != test.wantCall {
				t.Fatalf("last call = %q, want %q (all %v)", calls[len(calls)-1], test.wantCall, calls)
			}
			for _, call := range calls {
				if call == "yield" || call == "complete" {
					t.Fatalf("commit failure attempted post-commit mutation %q", call)
				}
			}
		})
	}
}

func TestAdapterFailureTransitionsAndRedaction(t *testing.T) {
	t.Parallel()
	key := testKey("00000000-0000-0000-0000-000000000001", "provider", "stream")
	tests := []struct {
		name         string
		attemptCount int
		adapterErr   error
		wantCall     string
		wantCode     string
	}{
		{
			name: "retry", adapterErr: &SafeError{
				Code: "indexer_rate_limited", PublicMessage: "Indexer is temporarily rate limited.",
				Retryable: true, Cause: errors.New("super-secret provider token"),
			}, wantCall: "retry", wantCode: "indexer_rate_limited",
		},
		{
			name: "permanent", adapterErr: &SafeError{
				Code: "indexer_account_invalid", PublicMessage: "Wallet history is unavailable for this address.",
				Retryable: false, Cause: errors.New("super-secret provider response"),
			}, wantCall: "fail", wantCode: "indexer_account_invalid",
		},
		{
			name: "exhausted", attemptCount: 4, adapterErr: &SafeError{
				Code: "indexer_rate_limited", PublicMessage: "Indexer is temporarily rate limited.",
				Retryable: true, Cause: errors.New("super-secret provider token"),
			}, wantCall: "exhaust", wantCode: "history_backfill_attempts_exhausted",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			store := &fakeStore{}
			adapter := &fakeAdapter{key: key, fetchFn: func(context.Context, Job) (Page, error) {
				return Page{}, test.adapterErr
			}}
			worker := newTestWorker(t, store, testConfig(), adapter)
			job := claimedJob(worker.Owner(), key)
			job.AttemptCount = test.attemptCount
			store.claimFn = func(context.Context, string, []AdapterKey, time.Duration) (*Job, error) { return &job, nil }
			assertFailure := func(_ context.Context, _ Job, failure SafeError) error {
				if failure.Code != test.wantCode {
					t.Fatalf("failure code = %q, want %q", failure.Code, test.wantCode)
				}
				if failure.Cause != nil || strings.Contains(failure.PublicMessage, "super-secret") {
					t.Fatalf("persisted failure was not redacted: %#v", failure)
				}
				return nil
			}
			store.retryFn = func(ctx context.Context, job Job, failure SafeError, delay time.Duration) error {
				if delay <= 0 {
					t.Fatal("retry delay is not positive")
				}
				return assertFailure(ctx, job, failure)
			}
			store.failFn = assertFailure
			store.exhaustFn = assertFailure

			handled, err := worker.RunOnce(context.Background())
			if !handled || err == nil {
				t.Fatalf("failure RunOnce = (%v, %v)", handled, err)
			}
			if strings.Contains(err.Error(), "super-secret") {
				t.Fatalf("worker error leaked private cause: %v", err)
			}
			calls := store.snapshotCalls()
			if calls[len(calls)-1] != test.wantCall {
				t.Fatalf("last call = %q, want %q (all %v)", calls[len(calls)-1], test.wantCall, calls)
			}
		})
	}
}

// Back-pressure is retried even with one attempt left, spends none, waits by the job's deliveries, and fails no task
// cycle: an outage of any length must not take /readyz with it, so the cause goes to a WARN line and last_error.
func TestBackPressureSpendsNoAttempt(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	key := testKey("00000000-0000-0000-0000-000000000001", "provider", "stream")
	store := &fakeStore{}
	waiting := BackPressure("indexer_unavailable", errors.New("super-secret provider token"))
	waiting.Diagnostic = "the indexer at INDEXER_URL failed"
	adapter := &fakeAdapter{key: key, fetchFn: func(context.Context, Job) (Page, error) { return Page{}, waiting }}
	config := testConfig()
	config.RetryBaseDelay, config.RetryMaximumDelay = time.Second, time.Minute
	worker := newTestWorker(t, store, config, adapter)
	job := claimedJob(worker.Owner(), key)
	job.AttemptCount, job.DeliveryCount = job.MaxAttempts-1, 4
	store.claimFn = func(context.Context, string, []AdapterKey, time.Duration) (*Job, error) { return &job, nil }
	var persisted *SafeError
	var waited time.Duration
	store.retryFn = func(_ context.Context, _ Job, failure SafeError, delay time.Duration) error {
		persisted, waited = &failure, delay
		return nil
	}
	handled, err := worker.RunOnce(context.Background())
	if !handled || err != nil {
		t.Fatalf("RunOnce = (%v, %v), want a handled cycle that fails nothing", handled, err)
	}
	logged := logs.String()
	if !strings.Contains(logged, "level=WARN") || !strings.Contains(logged, "spending no attempt") ||
		!strings.Contains(logged, "code=indexer_unavailable") || !strings.Contains(logged, waiting.Diagnostic) ||
		strings.Contains(logged, "super-secret") {
		t.Fatalf("logged %q, want one WARN line naming the code and diagnostic, never the cause", logged)
	}
	if calls := store.snapshotCalls(); calls[len(calls)-1] != "retry" {
		t.Fatalf("calls %v, want back-pressure retried with one attempt left", calls)
	}
	if persisted == nil || !persisted.BackPressure || persisted.Diagnostic != waiting.Diagnostic || persisted.Cause != nil {
		t.Fatalf("persisted %#v, want the redacted back-pressure failure with its diagnostic", persisted)
	}
	if waited != 8*time.Second {
		t.Fatalf("waited %s, want 8s: the fourth delivery's doubling of the 1s base", waited)
	}
}

// The spent budget names what spent its last attempt, so the operator sees the cause, not only the count.
func TestAnExhaustedJobNamesItsLastAttemptsCause(t *testing.T) {
	t.Parallel()
	key := testKey("00000000-0000-0000-0000-000000000001", "provider", "stream")
	store := &fakeStore{}
	adapter := &fakeAdapter{key: key, fetchFn: func(context.Context, Job) (Page, error) {
		return Page{}, &SafeError{Code: "indexer_rate_limited", PublicMessage: "Indexer is temporarily rate limited.",
			Retryable: true, Diagnostic: "the indexer at INDEXER_URL refused"}
	}}
	worker := newTestWorker(t, store, testConfig(), adapter)
	job := claimedJob(worker.Owner(), key)
	job.AttemptCount = job.MaxAttempts - 1
	store.claimFn = func(context.Context, string, []AdapterKey, time.Duration) (*Job, error) { return &job, nil }
	var persisted *SafeError
	store.exhaustFn = func(_ context.Context, _ Job, failure SafeError) error {
		persisted = &failure
		return nil
	}
	_, err := worker.RunOnce(context.Background())
	const cause = "its last attempt failed with code indexer_rate_limited: the indexer at INDEXER_URL refused"
	if persisted == nil || persisted.Code != "history_backfill_attempts_exhausted" || persisted.Diagnostic != cause {
		t.Fatalf("exhausted with %#v, want the diagnostic %q", persisted, cause)
	}
	if err == nil || !strings.Contains(err.Error(), cause) {
		t.Fatalf("RunOnce error %v, want it to name %q", err, cause)
	}
}

// The diagnostic is stored as text: what Postgres would refuse is dropped, never written.
func TestADiagnosticIsKeptOnlyWhenItCanBeStored(t *testing.T) {
	t.Parallel()
	for diagnostic, kept := range map[string]bool{
		"the indexer at INDEXER_URL failed": true,
		"a NUL \x00 byte":                   false,
		"invalid UTF-8 \xff":                false,
		strings.Repeat("a", 1001):           false,
	} {
		failure := normalizeFailure(&SafeError{Code: "indexer_down", PublicMessage: "Down.", Retryable: true,
			Diagnostic: diagnostic})
		if (failure.Diagnostic == diagnostic) != kept || (!kept && failure.Diagnostic != "") {
			t.Fatalf("diagnostic %q normalized to %q, want it kept: %v", diagnostic, failure.Diagnostic, kept)
		}
		if got := internalFailureText(failure); kept && got != "history backfill failed with code indexer_down: "+diagnostic {
			t.Fatalf("last_error %q does not carry the diagnostic", got)
		}
	}
	if normalizeFailure(&SafeError{Code: "indexer_down", PublicMessage: "Down.", BackPressure: true}).BackPressure {
		t.Fatal("a permanent failure was kept as back-pressure, so it would retry forever")
	}
}

func TestUnknownAdapterErrorUsesBoundedSafeFailure(t *testing.T) {
	t.Parallel()
	key := testKey("00000000-0000-0000-0000-000000000001", "provider", "stream")
	store := &fakeStore{}
	adapter := &fakeAdapter{key: key, fetchFn: func(context.Context, Job) (Page, error) {
		return Page{}, errors.New("rpc URL contains super-secret-api-key")
	}}
	worker := newTestWorker(t, store, testConfig(), adapter)
	job := claimedJob(worker.Owner(), key)
	store.claimFn = func(context.Context, string, []AdapterKey, time.Duration) (*Job, error) { return &job, nil }
	store.retryFn = func(_ context.Context, _ Job, failure SafeError, _ time.Duration) error {
		if failure.Code != "history_backfill_unavailable" || failure.Cause != nil ||
			strings.Contains(failure.PublicMessage, "super-secret") {
			t.Fatalf("unsafe normalized failure: %#v", failure)
		}
		return nil
	}
	_, err := worker.RunOnce(context.Background())
	if err == nil || strings.Contains(err.Error(), "super-secret") {
		t.Fatalf("returned error was not bounded: %v", err)
	}
}

func TestInvalidAdapterOutputFailsPermanently(t *testing.T) {
	t.Parallel()
	key := testKey("00000000-0000-0000-0000-000000000001", "provider", "stream")
	t.Run("nonadvancing page", func(t *testing.T) {
		store := &fakeStore{}
		adapter := &fakeAdapter{key: key, fetchFn: func(_ context.Context, job Job) (Page, error) {
			return Page{OpaqueCursor: append(json.RawMessage(nil), job.OpaqueCursor...)}, nil
		}}
		worker := newTestWorker(t, store, testConfig(), adapter)
		job := claimedJob(worker.Owner(), key)
		store.claimFn = func(context.Context, string, []AdapterKey, time.Duration) (*Job, error) { return &job, nil }
		store.failFn = func(_ context.Context, _ Job, failure SafeError) error {
			if failure.Code != "history_adapter_invalid_page" || failure.Retryable {
				t.Fatalf("invalid-page failure = %#v", failure)
			}
			return nil
		}
		_, err := worker.RunOnce(context.Background())
		if err == nil {
			t.Fatal("nonadvancing page returned no error")
		}
	})
}

func TestMissingOrInvalidFrozenBoundaryFailsClosed(t *testing.T) {
	t.Parallel()
	key := testKey("00000000-0000-0000-0000-000000000001", "provider", "stream")
	tests := []struct {
		name     string
		boundary Boundary
	}{
		{name: "missing", boundary: nil},
		{name: "array", boundary: Boundary(`[]`)},
		{name: "invalid json", boundary: Boundary(`{"height":`)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			store := &fakeStore{}
			adapter := &fakeAdapter{key: key, fetchFn: func(context.Context, Job) (Page, error) {
				t.Fatal("public indexer was called without a valid scanner-owned boundary")
				return Page{}, nil
			}}
			worker := newTestWorker(t, store, testConfig(), adapter)
			job := claimedJob(worker.Owner(), key)
			job.FrozenUpperBoundary = test.boundary
			store.claimFn = func(context.Context, string, []AdapterKey, time.Duration) (*Job, error) { return &job, nil }

			handled, err := worker.RunOnce(context.Background())
			if !handled || !errors.Is(err, ErrInvalidBoundary) ||
				!strings.Contains(err.Error(), "invalid claimed history backfill job") {
				t.Fatalf("invalid-boundary RunOnce = (%v, %v)", handled, err)
			}
			assertNoTerminalMutation(t, store)
		})
	}
}

func TestAttemptTimeoutSchedulesRetry(t *testing.T) {
	t.Parallel()
	key := testKey("00000000-0000-0000-0000-000000000001", "provider", "stream")
	store := &fakeStore{}
	adapter := &fakeAdapter{key: key, fetchFn: func(ctx context.Context, _ Job) (Page, error) {
		<-ctx.Done()
		return Page{}, ctx.Err()
	}}
	config := testConfig()
	config.HeartbeatPeriod = 2 * time.Millisecond
	config.AttemptTimeout = 12 * time.Millisecond
	worker := newTestWorker(t, store, config, adapter)
	job := claimedJob(worker.Owner(), key)
	store.claimFn = func(context.Context, string, []AdapterKey, time.Duration) (*Job, error) { return &job, nil }
	store.retryFn = func(_ context.Context, _ Job, failure SafeError, _ time.Duration) error {
		if failure.Code != "history_backfill_timeout" || !failure.Retryable {
			t.Fatalf("timeout failure = %#v", failure)
		}
		return nil
	}

	handled, err := worker.RunOnce(context.Background())
	if !handled || err == nil || !strings.Contains(err.Error(), "history_backfill_timeout") {
		t.Fatalf("timeout RunOnce = (%v, %v)", handled, err)
	}
}

func TestContextCancellationNeverMutatesClaimedJob(t *testing.T) {
	t.Parallel()
	key := testKey("00000000-0000-0000-0000-000000000001", "provider", "stream")
	t.Run("before claim", func(t *testing.T) {
		store := &fakeStore{}
		worker := newTestWorker(t, store, testConfig(), &fakeAdapter{key: key})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		handled, err := worker.RunOnce(ctx)
		if handled || !errors.Is(err, context.Canceled) {
			t.Fatalf("pre-cancel RunOnce = (%v, %v)", handled, err)
		}
		if calls := store.snapshotCalls(); len(calls) != 0 {
			t.Fatalf("pre-cancel store calls = %v", calls)
		}
	})

	t.Run("during adapter", func(t *testing.T) {
		// A shutdown's cancellation is recorded as a retry that spends no attempt: it is not the job's fault.
		store := &fakeStore{}
		started := make(chan struct{})
		adapter := &fakeAdapter{key: key, fetchFn: func(ctx context.Context, _ Job) (Page, error) {
			close(started)
			<-ctx.Done()
			return Page{}, ctx.Err()
		}}
		worker := newTestWorker(t, store, testConfig(), adapter)
		job := claimedJob(worker.Owner(), key)
		store.claimFn = func(context.Context, string, []AdapterKey, time.Duration) (*Job, error) { return &job, nil }
		var retries atomic.Int64
		var recorded SafeError
		store.retryFn = func(retryCtx context.Context, _ Job, failure SafeError, _ time.Duration) error {
			if err := retryCtx.Err(); err != nil {
				t.Errorf("failure evidence was written on a dead context: %v", err)
			}
			retries.Add(1)
			recorded = failure
			return nil
		}
		ctx, cancel := context.WithCancel(context.Background())
		result := make(chan error, 1)
		go func() {
			_, err := worker.RunOnce(ctx)
			result <- err
		}()
		<-started
		cancel()
		if err := <-result; !errors.Is(err, context.Canceled) {
			t.Fatalf("during-adapter cancellation error = %v", err)
		}
		if retries.Load() != 1 {
			t.Fatalf("cancellation recorded %d retries, want exactly 1", retries.Load())
		}
		if recorded.Code != "history_backfill_cancelled" || !recorded.Retryable || !recorded.BackPressure {
			t.Fatalf("cancellation evidence = %#v, want a retry that spends no attempt", recorded)
		}
		for _, call := range store.snapshotCalls() {
			switch call {
			case "commit", "yield", "complete", "fail", "exhaust":
				t.Fatalf("cancellation took the %q transition", call)
			}
		}
	})

	t.Run("during heartbeat", func(t *testing.T) {
		// A shutdown that cuts a heartbeat short is no more the job's fault than one that cuts a read.
		inHeartbeat := make(chan struct{})
		var once sync.Once
		store := &fakeStore{heartbeatFn: func(ctx context.Context, _ Job, _ time.Duration) error {
			once.Do(func() { close(inHeartbeat) })
			<-ctx.Done()
			return ctx.Err()
		}}
		adapter := &fakeAdapter{key: key, fetchFn: func(ctx context.Context, _ Job) (Page, error) {
			<-ctx.Done()
			return Page{}, ctx.Err()
		}}
		config := testConfig()
		config.HeartbeatPeriod = 2 * time.Millisecond
		worker := newTestWorker(t, store, config, adapter)
		job := claimedJob(worker.Owner(), key)
		store.claimFn = func(context.Context, string, []AdapterKey, time.Duration) (*Job, error) { return &job, nil }
		var recorded SafeError
		store.retryFn = func(_ context.Context, _ Job, failure SafeError, _ time.Duration) error {
			recorded = failure
			return nil
		}
		ctx, cancel := context.WithCancel(context.Background())
		result := make(chan error, 1)
		go func() {
			_, err := worker.RunOnce(ctx)
			result <- err
		}()
		<-inHeartbeat
		cancel()
		<-result
		if recorded.Code != "history_backfill_heartbeat_failed" || !recorded.BackPressure {
			t.Fatalf("a heartbeat the shutdown cut short recorded %#v, want a retry that spends no attempt", recorded)
		}
	})

	t.Run("task deadline passed during adapter", func(t *testing.T) {
		// An adapter that outlives its attempt until the task's own deadline is a hang, not a shutdown: it spends.
		store := &fakeStore{}
		taskCtx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
		defer cancel()
		adapter := &fakeAdapter{key: key, fetchFn: func(context.Context, Job) (Page, error) {
			<-taskCtx.Done()
			return Page{}, taskCtx.Err()
		}}
		worker := newTestWorker(t, store, testConfig(), adapter)
		job := claimedJob(worker.Owner(), key)
		store.claimFn = func(context.Context, string, []AdapterKey, time.Duration) (*Job, error) { return &job, nil }
		var recorded SafeError
		store.retryFn = func(_ context.Context, _ Job, failure SafeError, _ time.Duration) error {
			recorded = failure
			return nil
		}
		if _, err := worker.RunOnce(taskCtx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("task-deadline RunOnce error = %v", err)
		}
		if recorded.Code != "history_backfill_cancelled" || recorded.BackPressure {
			t.Fatalf("task-deadline evidence = %#v, want a retry that spends an attempt", recorded)
		}
	})

	t.Run("after adapter failed", func(t *testing.T) {
		// Cancelled after the adapter failed: record its own failure, not a cancellation.
		store := &fakeStore{}
		adapter := &fakeAdapter{key: key, fetchFn: func(context.Context, Job) (Page, error) {
			return Page{}, &SafeError{
				Code: "history_provider_rejected", PublicMessage: "provider rejected", Retryable: false,
			}
		}}
		worker := newTestWorker(t, store, testConfig(), adapter)
		job := claimedJob(worker.Owner(), key)
		ctx, cancel := context.WithCancel(context.Background())
		store.claimFn = func(context.Context, string, []AdapterKey, time.Duration) (*Job, error) {
			return &job, nil
		}
		var failures atomic.Int64
		var recorded SafeError
		store.failFn = func(_ context.Context, _ Job, failure SafeError) error {
			failures.Add(1)
			recorded = failure
			return nil
		}
		// Cancel between the adapter returning and the outcome being recorded.
		adapter.fetchFn = func(context.Context, Job) (Page, error) {
			cancel()
			return Page{}, &SafeError{
				Code: "history_provider_rejected", PublicMessage: "provider rejected", Retryable: false,
			}
		}
		if _, err := worker.RunOnce(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("post-attempt cancellation error = %v", err)
		}
		if failures.Load() != 1 || recorded.Code != "history_provider_rejected" {
			t.Fatalf("post-attempt evidence = %d x %#v", failures.Load(), recorded)
		}
	})
}

func TestAttemptCannotOutliveItsTaskDeadline(t *testing.T) {
	t.Parallel()
	key := testKey("00000000-0000-0000-0000-000000000001", "provider", "stream")
	store := &fakeStore{}
	var attemptDeadline time.Time
	adapter := &fakeAdapter{key: key, fetchFn: func(ctx context.Context, _ Job) (Page, error) {
		attemptDeadline, _ = ctx.Deadline()
		<-ctx.Done()
		return Page{}, ctx.Err()
	}}
	config := testConfig()
	config.HeartbeatPeriod = 2 * time.Millisecond
	config.AttemptTimeout = time.Hour
	config.ShutdownBudget = 30 * time.Millisecond
	worker := newTestWorker(t, store, config, adapter)
	job := claimedJob(worker.Owner(), key)
	store.claimFn = func(context.Context, string, []AdapterKey, time.Duration) (*Job, error) { return &job, nil }
	var retries atomic.Int64
	var recorded SafeError
	store.retryFn = func(_ context.Context, _ Job, failure SafeError, _ time.Duration) error {
		retries.Add(1)
		recorded = failure
		return nil
	}

	taskCtx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	taskDeadline, _ := taskCtx.Deadline()
	handled, err := worker.RunOnce(taskCtx)

	if !handled || err == nil {
		t.Fatalf("clamped RunOnce = (%v, %v)", handled, err)
	}
	if retries.Load() != 1 || recorded.Code != "history_backfill_timeout" || !recorded.Retryable {
		t.Fatalf("clamped attempt evidence = %d x %#v", retries.Load(), recorded)
	}
	if attemptDeadline.IsZero() || !attemptDeadline.Before(taskDeadline) {
		t.Fatalf("attempt deadline %s is not inside task deadline %s", attemptDeadline, taskDeadline)
	}
	if remaining := taskDeadline.Sub(attemptDeadline); remaining < config.ShutdownBudget {
		t.Fatalf("attempt left %s for the %s shutdown budget", remaining, config.ShutdownBudget)
	}
	if ctxErr := taskCtx.Err(); ctxErr != nil {
		t.Fatalf("task deadline expired before the outcome was recorded: %v", ctxErr)
	}
}

// The refusal must come before Claim too, or the lease is held with nothing recorded.
func TestTaskDeadlineTooShortForTheBudgetRefusesBeforeAnyAttempt(t *testing.T) {
	t.Parallel()
	key := testKey("00000000-0000-0000-0000-000000000001", "provider", "stream")
	store := &fakeStore{}
	var fetches atomic.Int64
	adapter := &fakeAdapter{key: key, fetchFn: func(context.Context, Job) (Page, error) {
		fetches.Add(1)
		return Page{}, nil
	}}
	config := testConfig()
	config.ShutdownBudget = 150 * time.Millisecond
	worker := newTestWorker(t, store, config, adapter)
	job := claimedJob(worker.Owner(), key)
	store.claimFn = func(context.Context, string, []AdapterKey, time.Duration) (*Job, error) { return &job, nil }

	taskCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	handled, err := worker.RunOnce(taskCtx)
	if err == nil || !strings.Contains(err.Error(), "shutdown budget") {
		t.Fatalf("short-deadline RunOnce error = %v", err)
	}
	if handled {
		t.Fatal("refusing to start an attempt reported that a job was handled")
	}
	if fetches.Load() != 0 {
		t.Fatalf("an unaccountable attempt was started %d times", fetches.Load())
	}
	if calls := store.snapshotCalls(); len(calls) != 0 {
		t.Fatalf("the refusal touched the store: %v", calls)
	}
	assertNoTerminalMutation(t, store)
}

func TestCancellationAfterASuccessfulPageCommitsItOnTheShutdownBudget(t *testing.T) {
	t.Parallel()
	key := testKey("00000000-0000-0000-0000-000000000001", "provider", "stream")
	store := &fakeStore{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	adapter := &fakeAdapter{key: key, fetchFn: func(context.Context, Job) (Page, error) {
		page := Page{OpaqueCursor: json.RawMessage(`{"page":1}`), Payload: canonical.Batch{}, Done: false}
		cancel()
		return page, nil
	}}
	worker := newTestWorker(t, store, testConfig(), adapter)
	job := claimedJob(worker.Owner(), key)
	store.claimFn = func(context.Context, string, []AdapterKey, time.Duration) (*Job, error) { return &job, nil }
	var committed json.RawMessage
	store.commitFn = func(commitCtx context.Context, _ Job, page Page) error {
		if err := commitCtx.Err(); err != nil {
			t.Errorf("imported page was committed on a dead context: %v", err)
		}
		committed = append(json.RawMessage(nil), page.OpaqueCursor...)
		return nil
	}
	store.yieldFn = func(yieldCtx context.Context, _ Job) error {
		return yieldCtx.Err()
	}

	handled, err := worker.RunOnce(ctx)
	if !handled || err != nil {
		t.Fatalf("cancelled-after-success RunOnce = (%v, %v)", handled, err)
	}
	if string(committed) != `{"page":1}` {
		t.Fatalf("committed cursor = %q, want the page the adapter imported", committed)
	}
	for _, call := range store.snapshotCalls() {
		switch call {
		case "retry", "fail", "exhaust":
			t.Fatalf("a successful page took the %q transition", call)
		}
	}
	if calls := store.snapshotCalls(); calls[len(calls)-1] != "yield" {
		t.Fatalf("store calls = %v, want the page to end at yield", calls)
	}
}

func TestTheAttemptDeadlineDoesNotDiscardAPageTheAdapterAlreadyImported(t *testing.T) {
	t.Parallel()
	key := testKey("00000000-0000-0000-0000-000000000001", "provider", "stream")
	store := &fakeStore{}
	adapter := &fakeAdapter{key: key, fetchFn: func(context.Context, Job) (Page, error) {
		// The attempt deadline passes while the page is being handed back.
		time.Sleep(60 * time.Millisecond)
		return Page{OpaqueCursor: json.RawMessage(`{"page":1}`), Payload: canonical.Batch{}, Done: false}, nil
	}}
	config := testConfig()
	config.HeartbeatPeriod = 5 * time.Millisecond
	config.AttemptTimeout = 20 * time.Millisecond
	worker := newTestWorker(t, store, config, adapter)
	job := claimedJob(worker.Owner(), key)
	store.claimFn = func(context.Context, string, []AdapterKey, time.Duration) (*Job, error) { return &job, nil }
	var committed json.RawMessage
	store.commitFn = func(commitCtx context.Context, _ Job, page Page) error {
		if err := commitCtx.Err(); err != nil {
			t.Errorf("imported page was committed on a dead context: %v", err)
		}
		committed = append(json.RawMessage(nil), page.OpaqueCursor...)
		return nil
	}

	handled, err := worker.RunOnce(context.Background())
	if !handled || err != nil {
		t.Fatalf("expired-attempt RunOnce = (%v, %v); calls = %v", handled, err, store.snapshotCalls())
	}
	if string(committed) != `{"page":1}` {
		t.Fatalf("committed cursor = %q, want the page the adapter imported", committed)
	}
	for _, call := range store.snapshotCalls() {
		switch call {
		case "retry", "fail", "exhaust":
			t.Fatalf("an imported page took the %q transition", call)
		}
	}
}

func TestDisabledWorkerIsRefusedBeforeItExists(t *testing.T) {
	t.Parallel()
	key := testKey("00000000-0000-0000-0000-000000000001", "provider", "stream")
	registry, err := NewRegistry(&fakeAdapter{key: key})
	if err != nil {
		t.Fatalf("new registry: %v", err)
	}
	config := testConfig()
	config.Enabled = false

	worker, err := NewWorker(&fakeStore{}, registry, config)
	if worker != nil {
		t.Fatal("a disabled history worker was composed")
	}
	for _, phrase := range []string{
		"HISTORY_BACKFILL_WORKER_ENABLED=false is refused",
		"ActivationHook",
		"history_sync_status='pending'",
		"HISTORY_BACKFILL_WORKER_ENABLED=true",
		"docs/V1-DEFINITION-OF-DONE.md",
	} {
		if err == nil || !strings.Contains(err.Error(), phrase) {
			t.Fatalf("refusal must name %q, got %v", phrase, err)
		}
	}

	config.Enabled = true
	worker = newTestWorker(t, &fakeStore{}, config, &fakeAdapter{key: key})
	if err := worker.ProcessNext(context.Background()); err != nil {
		t.Fatalf("enabled ProcessNext: %v", err)
	}
}

func assertNoTerminalMutation(t *testing.T, store *fakeStore) {
	t.Helper()
	for _, call := range store.snapshotCalls() {
		switch call {
		case "commit", "yield", "complete", "retry", "fail", "exhaust":
			t.Fatalf("job was mutated through %q", call)
		}
	}
}

func TestTimedOutAttemptRecordsItsOutcomeThroughShutdown(t *testing.T) {
	t.Parallel()
	key := testKey("00000000-0000-0000-0000-000000000001", "provider", "stream")
	store := &fakeStore{}
	adapter := &fakeAdapter{key: key, fetchFn: func(ctx context.Context, _ Job) (Page, error) {
		<-ctx.Done()
		return Page{}, ctx.Err()
	}}
	config := testConfig()
	config.HeartbeatPeriod = 2 * time.Millisecond
	config.AttemptTimeout = 12 * time.Millisecond
	worker := newTestWorker(t, store, config, adapter)
	job := claimedJob(worker.Owner(), key)
	store.claimFn = func(context.Context, string, []AdapterKey, time.Duration) (*Job, error) { return &job, nil }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	writing := make(chan struct{})
	var retries atomic.Int64
	var writeErr error
	store.retryFn = func(retryCtx context.Context, _ Job, failure SafeError, _ time.Duration) error {
		// The process is asked to stop in the middle of recording the outcome.
		close(writing)
		cancel()
		<-ctx.Done()
		writeErr = retryCtx.Err()
		retries.Add(1)
		if failure.Code != "history_backfill_timeout" {
			t.Errorf("timeout failure = %#v", failure)
		}
		return nil
	}

	handled, err := worker.RunOnce(ctx)
	<-writing
	if !handled || err == nil {
		t.Fatalf("timed-out RunOnce = (%v, %v)", handled, err)
	}
	if writeErr != nil {
		t.Fatalf("the timeout outcome was written on a context that a stop signal "+
			"killed: %v — the attempt leaves no evidence and the job is retried forever",
			writeErr)
	}
	if retries.Load() != 1 {
		t.Fatalf("the timed-out attempt consumed %d attempts, want exactly 1", retries.Load())
	}
}

func TestAHeartbeatFailureStillConsumesItsAttempt(t *testing.T) {
	t.Parallel()
	key := testKey("00000000-0000-0000-0000-000000000001", "provider", "stream")
	store := &fakeStore{}
	// Not a lease loss: the lease was still ours, so the attempt must be paid for.
	transportFailure := errors.New("heartbeat transport failure")
	store.heartbeatFn = func(context.Context, Job, time.Duration) error {
		return transportFailure
	}
	adapter := &fakeAdapter{key: key, fetchFn: func(ctx context.Context, _ Job) (Page, error) {
		<-ctx.Done()
		return Page{}, ctx.Err()
	}}
	config := testConfig()
	config.HeartbeatPeriod = 2 * time.Millisecond
	config.AttemptTimeout = time.Minute
	worker := newTestWorker(t, store, config, adapter)
	job := claimedJob(worker.Owner(), key)
	store.claimFn = func(context.Context, string, []AdapterKey, time.Duration) (*Job, error) { return &job, nil }
	var retries atomic.Int64
	var recorded SafeError
	store.retryFn = func(_ context.Context, _ Job, failure SafeError, _ time.Duration) error {
		retries.Add(1)
		recorded = failure
		return nil
	}

	handled, err := worker.RunOnce(context.Background())
	if !handled || err == nil {
		t.Fatalf("heartbeat-failure RunOnce = (%v, %v)", handled, err)
	}
	if retries.Load() != 1 {
		t.Fatalf("a failed heartbeat consumed %d attempts, want exactly 1: the claim "+
			"query bumps delivery_count and gates on attempt_count, so a cycle that "+
			"moves neither is retried forever", retries.Load())
	}
	if !recorded.Retryable || recorded.BackPressure {
		t.Fatalf("heartbeat failure recorded %#v, want a retryable outcome that spends its attempt", recorded)
	}
}
