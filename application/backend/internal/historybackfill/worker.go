package historybackfill

import (
	"context"
	"errors"
	"fmt"
	"github.com/jackc/pgx/v5/pgconn"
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
	config = config.withDefaults()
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
	keys := w.registry.Keys()
	if len(keys) == 0 {
		return false, nil
	}

	// Before any store call: nothing is claimed until there is room to record
	// its outcome.
	attemptCtx, cancel, err := w.attemptContext(ctx)
	if err != nil {
		return false, err
	}
	defer cancel()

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
		// Unreachable with an exact-key Claim; let the lease expire rather than
		// terminally mutate the row.
		return true, fmt.Errorf("%w: %s", ErrAdapterUnavailable, job.Key())
	}

	var page Page
	adapterErr, heartbeatErr := w.withHeartbeat(attemptCtx, *job, func(callCtx context.Context) error {
		var fetchErr error
		page, fetchErr = adapter.FetchPage(callCtx, *job)
		return fetchErr
	})
	if heartbeatErr != nil {
		// A lost lease must write nothing: the row belongs to another replica.
		if errors.Is(heartbeatErr, ErrLeaseLost) {
			return true, heartbeatErr
		}
		// Any other heartbeat failure happened under our lease, so the attempt
		// must be paid for or the job retries without limit. Detached: the
		// heartbeat cancelled the attempt context when it failed.
		writeCtx, release := context.WithTimeout(
			context.WithoutCancel(ctx), w.config.ShutdownBudget)
		defer release()
		return true, errors.Join(heartbeatErr, w.handleFailure(writeCtx, *job, &SafeError{
			Code:          "history_backfill_heartbeat_failed",
			PublicMessage: "Wallet history synchronization was interrupted and will be retried.",
			Retryable:     true,
			Cause:         heartbeatErr,
		}))
	}
	if failureErr := w.callFailure(ctx, attemptCtx, *job, adapterErr); failureErr != nil {
		return true, failureErr
	}
	// A page read during a cancellation is still committed, on the shutdown
	// budget: a successful page is the one outcome the budget exists for.
	writeCtx := ctx
	if ctx.Err() != nil {
		var release context.CancelFunc
		writeCtx, release = context.WithTimeout(context.WithoutCancel(ctx), w.config.ShutdownBudget)
		defer release()
	}
	if err := page.validate(job.OpaqueCursor); err != nil {
		return true, w.handleFailure(writeCtx, *job, &SafeError{
			Code:          "history_adapter_invalid_page",
			PublicMessage: "Wallet history synchronization is unavailable for this provider.",
			Retryable:     false,
			Cause:         err,
		})
	}
	if err := w.store.CommitPage(writeCtx, *job, page); err != nil {
		if ctxErr := writeCtx.Err(); ctxErr != nil {
			return true, ctxErr
		}
		if errors.Is(err, ErrLeaseLost) {
			return true, err
		}
		return true, w.handleFailure(writeCtx, *job, commitPageFailure(err))
	}

	// CommitPage reset the durable failure count; keep the fence consistent.
	job.AttemptCount = 0
	job.OpaqueCursor = append(job.OpaqueCursor[:0:0], page.OpaqueCursor...)
	if page.Done {
		return true, w.store.Complete(writeCtx, *job)
	}
	return true, w.store.Yield(writeCtx, *job)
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
		Diagnostic:    safeCommitDiagnostic(err),
	}
}

// safeCommitDiagnostic names what refused a page commit without quoting any
// error text: the SQLSTATE, constraint and table of a database refusal, the
// context state of a timeout, or the leaf error's type. "history_page_commit_
// failed" seven times in a row told an operator nothing on Nile (2026-09-14);
// this tells them which fence, and still cannot leak a connection string.
func safeCommitDiagnostic(err error) string {
	var databaseError *pgconn.PgError
	if errors.As(err, &databaseError) {
		diagnostic := "sqlstate " + databaseError.Code
		if databaseError.ConstraintName != "" {
			diagnostic += " constraint " + databaseError.ConstraintName
		}
		if databaseError.TableName != "" {
			diagnostic += " table " + databaseError.TableName
		}
		return diagnostic
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "context deadline exceeded"
	}
	if errors.Is(err, context.Canceled) {
		return "context canceled"
	}
	leaf := err
	for {
		next := errors.Unwrap(leaf)
		if next == nil {
			break
		}
		leaf = next
	}
	return fmt.Sprintf("%T", leaf)
}

// failureDiagnostic is the writer-side detail a failure may carry into the
// task log; empty for every adapter failure, so nothing a provider said is
// ever echoed.
func failureDiagnostic(adapterErr error) string {
	var safe *SafeError
	if errors.As(adapterErr, &safe) && safe != nil && safe.Diagnostic != "" {
		return ": " + safe.Diagnostic
	}
	return ""
}

// attemptContext keeps one attempt strictly inside the task runner's deadline
// with the shutdown budget left over to record its outcome; a killed attempt
// persists nothing and the job would retry without limit. Clamping is not a
// refusal: a short task timeout is a legitimate way to run a lane in slices.
func (w *Worker) attemptContext(ctx context.Context) (context.Context, context.CancelFunc, error) {
	deadline, bounded := ctx.Deadline()
	if !bounded {
		attemptCtx, cancel := context.WithTimeout(ctx, w.config.AttemptTimeout)
		return attemptCtx, cancel, nil
	}
	// An absolute deadline, or the budget is short by this function's own time.
	latest := deadline.Add(-w.config.ShutdownBudget)
	if !latest.After(time.Now()) {
		return nil, nil, fmt.Errorf(
			"history backfill task deadline is %s away, which leaves nothing for the %s shutdown budget",
			time.Until(deadline), w.config.ShutdownBudget,
		)
	}
	if own := time.Now().Add(w.config.AttemptTimeout); own.Before(latest) {
		attemptCtx, cancel := context.WithDeadline(ctx, own)
		return attemptCtx, cancel, nil
	}
	attemptCtx, cancel := context.WithDeadline(ctx, latest)
	return attemptCtx, cancel, nil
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

// callFailure persists the outcome of one adapter attempt. A cancelled attempt
// is recorded like any other failure, on a context detached from the
// cancellation and bounded by the shutdown budget: abandoning it with nothing
// written leaves a job retried without limit.
func (w *Worker) callFailure(parentCtx, attemptCtx context.Context, job Job, adapterErr error) error {
	// An attempt that produced a page has no failure to record; RunOnce
	// commits it on the shutdown budget.
	if adapterErr == nil {
		return nil
	}
	cancelled := parentCtx.Err() != nil
	switch {
	case errors.Is(attemptCtx.Err(), context.DeadlineExceeded) && !cancelled:
		// Detached: a timed-out attempt is exactly when the parent is closest
		// to expiring, and a SIGTERM mid-write would lose the only evidence.
		writeCtx, cancel := context.WithTimeout(
			context.WithoutCancel(parentCtx), w.config.ShutdownBudget)
		defer cancel()
		return w.handleFailure(writeCtx, job, &SafeError{
			Code:          "history_backfill_timeout",
			PublicMessage: "Wallet history synchronization timed out and will be retried.",
			Retryable:     true,
			Cause:         context.DeadlineExceeded,
		})
	case cancelled:
		// Only a failure that IS the cancellation is relabelled.
		failure := adapterErr
		if errors.Is(adapterErr, context.Canceled) || errors.Is(adapterErr, context.DeadlineExceeded) {
			failure = &SafeError{
				Code:          "history_backfill_cancelled",
				PublicMessage: "Wallet history synchronization was interrupted and will be retried.",
				Retryable:     true,
				Cause:         parentCtx.Err(),
			}
		}
		writeCtx, cancel := context.WithTimeout(context.WithoutCancel(parentCtx), w.config.ShutdownBudget)
		defer cancel()
		return errors.Join(parentCtx.Err(), w.handleFailure(writeCtx, job, failure))
	default:
		return w.handleFailure(parentCtx, job, adapterErr)
	}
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
		return fmt.Errorf("history backfill retry scheduled with code %s%s", failure.Code, failureDiagnostic(adapterErr))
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
		return fmt.Errorf("history backfill exhausted its retry budget with code %s%s", exhausted.Code, failureDiagnostic(adapterErr))
	}
	if err := w.store.Fail(ctx, job, failure); err != nil {
		return err
	}
	return fmt.Errorf("history backfill failed permanently with code %s%s", failure.Code, failureDiagnostic(adapterErr))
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
