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

	// Before any store call. A deadline too short to record an outcome used to
	// be discovered AFTER Claim had taken the lease: the job was held by a
	// worker that then returned without writing anything, so the row kept its
	// attempt_count and waited out the lease for a replica that would do the
	// same. Nothing is claimed until there is room to account for it.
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
		// Exact-key Claim should make this unreachable. Do not terminally mutate
		// the row when a buggy store violates its capability filter; the lease
		// expires and an operator can restore the matching adapter safely.
		return true, fmt.Errorf("%w: %s", ErrAdapterUnavailable, job.Key())
	}

	var page Page
	adapterErr, heartbeatErr := w.withHeartbeat(attemptCtx, *job, func(callCtx context.Context) error {
		var fetchErr error
		page, fetchErr = adapter.FetchPage(callCtx, *job)
		return fetchErr
	})
	if heartbeatErr != nil {
		// A LOST lease is the one heartbeat failure that must write nothing: the
		// row belongs to another replica now, and two workers recording outcomes
		// for one job is worse than neither doing it.
		if errors.Is(heartbeatErr, ErrLeaseLost) {
			return true, heartbeatErr
		}
		// Every other heartbeat failure happened while the lease was still ours,
		// so the attempt is real and has to be paid for. Without this the cycle
		// ends having moved nothing: the claim query re-takes the row on
		// `status = 'running' AND lease_expires_at <= now`, bumps delivery_count
		// and leaves attempt_count alone while gating on it — so the job is
		// retried without limit, and the wallet stays at
		// history_sync_status = 'pending', which every consolidation query
		// requires to be 'completed'.
		//
		// Detached and budgeted for the same reason the cancelled branch is: the
		// heartbeat cancels the attempt context when it fails, so the context
		// this would otherwise write on is already dead.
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
	// The adapter has already read this page from the provider. If the process
	// was cancelled while it did, committing on the cancelled context throws
	// that work away and charges the attempt for nothing — the shutdown budget
	// exists to persist exactly one outcome, and a successful page is one.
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

	// Store.CommitPage has reset the durable consecutive failure count. Keep
	// the fence object passed to the next transition consistent with that row.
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
	}
}

// attemptContext keeps one attempt strictly inside whatever deadline the task
// runner imposed, with the shutdown budget left over to record its outcome.
//
// Without this the two deadlines are unrelated numbers set in different files:
// four chains ship a 120s history task timeout against a 10m attempt timeout,
// so the task deadline always wins, the attempt is killed before its own
// timeout can fire, and the killed attempt is the one case that used to persist
// nothing. The row keeps its old attempt_count, the lease expires, another
// replica claims it, and the same 120s produces the same nothing — a job
// retried without limit that never reaches a terminal state.
//
// Clamping is deliberately not a refusal. A short task timeout is a legitimate
// way to run a lane in small slices; what must not happen is an attempt that
// cannot outlive its own failure record.
func (w *Worker) attemptContext(ctx context.Context) (context.Context, context.CancelFunc, error) {
	deadline, bounded := ctx.Deadline()
	if !bounded {
		attemptCtx, cancel := context.WithTimeout(ctx, w.config.AttemptTimeout)
		return attemptCtx, cancel, nil
	}
	// An absolute deadline, not a duration: a duration is measured from the
	// moment it is computed, so it would leave the budget short by however long
	// this function itself took.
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

// callFailure persists the outcome of one adapter attempt.
//
// The interesting case is the cancelled one. The task timeout and process
// shutdown cancel the PARENT context, and this used to return that error
// immediately — abandoning the attempt with nothing written. The row keeps its
// old attempt_count, the lease expires, another replica claims it, and if the
// attempt is slower than the task timeout the loop repeats forever: a job that
// is retried without limit, makes no progress, and never reaches a terminal
// state, because the only evidence of the failure was a returned error.
//
// So a cancelled attempt is recorded like any other failed attempt, on a
// context detached from the cancellation, bounded by the shutdown budget. The
// attempt is consumed exactly once — the same single Retry/Exhaust/Fail
// transition every other failure takes.
func (w *Worker) callFailure(parentCtx, attemptCtx context.Context, job Job, adapterErr error) error {
	// An attempt that produced a page has no failure to record, whichever
	// deadline elapsed while the page was being handed back. Recording one
	// discards work the provider has already been paid for AND charges the
	// attempt for it, so the next replica re-reads the same page from scratch.
	// RunOnce commits it on the shutdown budget instead.
	if adapterErr == nil {
		return nil
	}
	cancelled := parentCtx.Err() != nil
	switch {
	case errors.Is(attemptCtx.Err(), context.DeadlineExceeded) && !cancelled:
		// On the shutdown budget, detached, for the same reason the cancelled
		// branch is: the parent is alive at this instant but nothing keeps it
		// alive, and a timed-out attempt is precisely when the parent is closest
		// to expiring — the attempt deadline is the task deadline minus this
		// budget whenever the task bounded it. Writing on the parent means a
		// SIGTERM arriving mid-write loses the only evidence the attempt
		// happened, and the row goes back to being retried without limit.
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
		// The adapter's own failure is recorded as itself; only a failure that
		// IS the cancellation is relabelled.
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
