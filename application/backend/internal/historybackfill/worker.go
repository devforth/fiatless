package historybackfill

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"fiatless/internal/chainsync/canonical"

	"github.com/google/uuid"
)

type Worker struct {
	store    Store
	registry *Registry
	config   Config
	owner    string
}

func NewWorker(store Store, registry *Registry, config Config) (*Worker, error) {
	if interfaceIsNil(store) || registry == nil {
		return nil, errors.New("history backfill worker requires a store and adapter registry")
	}
	if err := config.Validate(); err != nil {
		return nil, err
	}
	owner := strings.TrimSpace(config.WorkerID)
	if owner == "" {
		hostname, err := os.Hostname()
		if err != nil || strings.TrimSpace(hostname) == "" {
			hostname = "fiatless"
		}
		owner = fmt.Sprintf("%s:%s", hostname, uuid.NewString())
	}
	if len(owner) > 255 {
		return nil, errors.New("history backfill worker id exceeds 255 characters")
	}
	return &Worker{store: store, registry: registry, config: config, owner: owner}, nil
}

func (w *Worker) Owner() string { return w.owner }

func (w *Worker) Config() Config { return w.config }

// RunOnce finalizes one already-exhausted row or processes at most one page.
// Limiting a delivery to one page prevents a large wallet from monopolizing a
// replica. A successful nonterminal page is yielded immediately and does not
// consume retry budget.
func (w *Worker) RunOnce(ctx context.Context) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if !w.config.Enabled {
		return false, nil
	}
	keys := w.registry.Keys()
	if len(keys) == 0 {
		return false, nil
	}

	finalized, err := w.store.FinalizeExhausted(ctx, keys)
	if err != nil || finalized {
		return finalized, err
	}

	job, err := w.store.Claim(ctx, w.owner, keys, w.config.LeaseDuration)
	if errors.Is(err, ErrNoJob) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if job == nil {
		return false, errors.New("history backfill store returned a nil claimed job")
	}
	if err := job.validateClaim(w.owner); err != nil {
		return true, fmt.Errorf("invalid claimed history backfill job: %w", err)
	}
	adapter, ok := w.registry.Adapter(job.Key())
	if !ok {
		// Exact-key Claim should make this unreachable. Do not terminally mutate
		// the row when a buggy store violates its capability filter; the lease
		// expires and an operator can restore the matching adapter safely.
		return true, fmt.Errorf("%w: %s", ErrAdapterUnavailable, job.Key())
	}

	attemptCtx, cancel := context.WithTimeout(ctx, w.config.AttemptTimeout)
	defer cancel()

	var page Page
	adapterErr, heartbeatErr := w.withHeartbeat(attemptCtx, *job, func(callCtx context.Context) error {
		var fetchErr error
		page, fetchErr = adapter.FetchPage(callCtx, *job)
		return fetchErr
	})
	if heartbeatErr != nil {
		return true, heartbeatErr
	}
	if failureErr := w.callFailure(ctx, attemptCtx, *job, adapterErr); failureErr != nil {
		return true, failureErr
	}
	if err := page.validate(job.OpaqueCursor); err != nil {
		return true, w.handleFailure(ctx, *job, &SafeError{
			Code:          "history_adapter_invalid_page",
			PublicMessage: "Wallet history synchronization is unavailable for this provider.",
			Retryable:     false,
			Cause:         err,
		})
	}
	if err := w.store.CommitPage(ctx, *job, page); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return true, ctxErr
		}
		if errors.Is(err, ErrLeaseLost) {
			return true, err
		}
		return true, w.handleFailure(ctx, *job, commitPageFailure(err))
	}

	// Store.CommitPage has reset the durable consecutive failure count. Keep
	// the fence object passed to the next transition consistent with that row.
	job.AttemptCount = 0
	job.OpaqueCursor = append(job.OpaqueCursor[:0:0], page.OpaqueCursor...)
	if page.Done {
		return true, w.store.Complete(ctx, *job)
	}
	return true, w.store.Yield(ctx, *job)
}

func commitPageFailure(err error) *SafeError {
	var rollbackFailure *pageRollbackHandlerError
	if errors.As(err, &rollbackFailure) {
		return &SafeError{
			Code:          "history_page_rollback_evidence_failed",
			PublicMessage: "Wallet history synchronization could not preserve conflict evidence and will be retried.",
			Retryable:     true,
			Cause:         err,
		}
	}
	if errors.Is(err, canonical.ErrContentConflict) {
		return &SafeError{
			Code:          "history_canonical_content_conflict",
			PublicMessage: "Wallet history synchronization found conflicting provider data.",
			Retryable:     false,
			Cause:         err,
		}
	}
	if errors.Is(err, canonical.ErrInvalidBatch) || errors.Is(err, ErrInvalidPage) ||
		errors.Is(err, ErrInvalidBoundary) {
		return &SafeError{
			Code:          "history_page_commit_rejected",
			PublicMessage: "Wallet history synchronization received invalid provider data.",
			Retryable:     false,
			Cause:         err,
		}
	}
	return &SafeError{
		Code:          "history_page_commit_failed",
		PublicMessage: "Wallet history synchronization could not save progress and will be retried.",
		Retryable:     true,
		Cause:         err,
	}
}

// ProcessNext adapts RunOnce to the background-task signature. An empty queue
// is success; persisted retry/failure errors remain visible to process logs.
func (w *Worker) ProcessNext(ctx context.Context) error {
	_, err := w.RunOnce(ctx)
	return err
}

// RetryDelay returns capped exponential backoff for the one-based consecutive
// failure number that Retry is about to persist.
func (w *Worker) RetryDelay(failureCount int) time.Duration {
	if failureCount <= 1 {
		return w.config.RetryBaseDelay
	}
	delay := w.config.RetryBaseDelay
	for step := 1; step < failureCount; step++ {
		if delay >= w.config.RetryMaximumDelay/2 {
			return w.config.RetryMaximumDelay
		}
		delay *= 2
	}
	if delay > w.config.RetryMaximumDelay {
		return w.config.RetryMaximumDelay
	}
	return delay
}

func (w *Worker) callFailure(parentCtx, attemptCtx context.Context, job Job, adapterErr error) error {
	if err := parentCtx.Err(); err != nil {
		return err
	}
	if errors.Is(attemptCtx.Err(), context.DeadlineExceeded) {
		return w.handleFailure(parentCtx, job, &SafeError{
			Code:          "history_backfill_timeout",
			PublicMessage: "Wallet history synchronization timed out and will be retried.",
			Retryable:     true,
			Cause:         context.DeadlineExceeded,
		})
	}
	if adapterErr != nil {
		return w.handleFailure(parentCtx, job, adapterErr)
	}
	return nil
}

func (w *Worker) handleFailure(ctx context.Context, job Job, adapterErr error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	failure := normalizeFailure(adapterErr)
	nextFailureCount := job.AttemptCount + 1
	if failure.Retryable && nextFailureCount < job.MaxAttempts {
		if err := w.store.Retry(ctx, job, failure, w.RetryDelay(nextFailureCount)); err != nil {
			return err
		}
		return fmt.Errorf("history backfill retry scheduled with code %s", failure.Code)
	}
	if failure.Retryable {
		exhausted := SafeError{
			Code:          "history_backfill_attempts_exhausted",
			PublicMessage: "Wallet history synchronization could not be completed.",
			Retryable:     false,
		}
		if err := w.store.Exhaust(ctx, job, exhausted); err != nil {
			return err
		}
		return fmt.Errorf("history backfill exhausted its retry budget with code %s", exhausted.Code)
	}
	if err := w.store.Fail(ctx, job, failure); err != nil {
		return err
	}
	return fmt.Errorf("history backfill failed permanently with code %s", failure.Code)
}

func (w *Worker) withHeartbeat(
	ctx context.Context,
	job Job,
	call func(context.Context) error,
) (callErr error, heartbeatErr error) {
	callCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stopHeartbeat := make(chan struct{})
	heartbeatDone := make(chan error, 1)
	go func() {
		ticker := time.NewTicker(w.config.HeartbeatPeriod)
		defer ticker.Stop()
		for {
			select {
			case <-stopHeartbeat:
				heartbeatDone <- nil
				return
			case <-callCtx.Done():
				heartbeatDone <- nil
				return
			case <-ticker.C:
				if err := w.store.Heartbeat(callCtx, job, w.config.LeaseDuration); err != nil {
					cancel()
					heartbeatDone <- err
					return
				}
			}
		}
	}()

	callErr = call(callCtx)
	close(stopHeartbeat)
	heartbeatErr = <-heartbeatDone
	return callErr, heartbeatErr
}
