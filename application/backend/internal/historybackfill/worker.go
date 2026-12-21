package historybackfill

import (
	"context"
	"errors"
	"fmt"
	"github.com/jackc/pgx/v5/pgconn"
	"os"
	"runtime/debug"
	"strings"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/applog"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"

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

// RunOnce handles at most one page, so one large wallet cannot monopolize a replica.
func (w *Worker) RunOnce(ctx context.Context) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	keys := w.registry.Keys()
	if len(keys) == 0 {
		return false, nil
	}

	// Before any store call: claim nothing until there is room to record its outcome.
	attemptCtx, cancel, err := w.attemptContext(ctx)
	if err != nil {
		return false, err
	}
	defer cancel()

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
		// Unreachable with an exact-key Claim; let the lease expire rather than mutate the row.
		return true, fmt.Errorf("%w: %s", ErrAdapterUnavailable, job.Key())
	}

	var page Page
	adapterErr, heartbeatErr := w.withHeartbeat(attemptCtx, *job, func(callCtx context.Context) (fetchErr error) {
		// A page that panics would keep its lease and be claimed again forever; it spends an attempt instead.
		defer func() {
			if recovered := recover(); recovered != nil {
				applog.L().Error("history adapter panicked", "job_id", job.ID, "blockchain_id", job.BlockchainID,
					"panic", recovered, "stack", string(debug.Stack()))
				fetchErr = &SafeError{
					Code:          "history_adapter_panicked",
					PublicMessage: "Wallet history synchronization hit an internal error and will be retried.",
					Retryable:     true,
					Diagnostic:    "the history adapter panicked reading this page; report the stack logged as 'history adapter panicked'",
				}
			}
		}()
		page, fetchErr = adapter.FetchPage(callCtx, *job)
		return fetchErr
	})
	if heartbeatErr != nil {
		// A lost lease must write nothing: the row belongs to another replica.
		if errors.Is(heartbeatErr, ErrLeaseLost) {
			return true, heartbeatErr
		}
		// Charge any other heartbeat failure or the job retries without limit; detached because the
		// heartbeat already cancelled the attempt context.
		writeCtx, release := context.WithTimeout(
			context.WithoutCancel(ctx), w.config.ShutdownBudget)
		defer release()
		return true, errors.Join(heartbeatErr, w.handleFailure(writeCtx, *job, &SafeError{
			Code:          "history_backfill_heartbeat_failed",
			PublicMessage: "Wallet history synchronization was interrupted and will be retried.",
			Retryable:     true,
			// A shutdown that cut the heartbeat short spends nothing, as one that cuts a read.
			BackPressure: errors.Is(ctx.Err(), context.Canceled),
			Cause:        heartbeatErr,
		}))
	}
	// A failed read ends the cycle even when its outcome, back-pressure, is no error.
	if adapterErr != nil {
		return true, w.callFailure(ctx, attemptCtx, *job, adapterErr)
	}
	// A page read during cancellation is still committed, on the shutdown budget.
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
	if _, ok := errors.AsType[*pageRollbackHandlerError](err); ok {
		return &SafeError{
			Code:          "history_page_rollback_evidence_failed",
			PublicMessage: "Wallet history synchronization could not preserve conflict evidence and will be retried.",
			Retryable:     true,
			Cause:         err,
		}
	}
	// A page writer's own refusal already names its code and whether it spends an attempt.
	if refused, ok := errors.AsType[*SafeError](err); ok {
		return refused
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
	// Another writer of the same kept rows won a deadlock or serialization race: the page rolled back whole and
	// commits on its retry, so it spends no attempt.
	if databaseError, ok := errors.AsType[*pgconn.PgError](err); ok &&
		(databaseError.Code == "40P01" || databaseError.Code == "40001") {
		lost := BackPressure("history_page_lost_lock_race", err)
		lost.Diagnostic = safeCommitDiagnostic(err)
		return lost
	}
	return &SafeError{
		Code:          "history_page_commit_failed",
		PublicMessage: "Wallet history synchronization could not save progress and will be retried.",
		Retryable:     true,
		Cause:         err,
		Diagnostic:    safeCommitDiagnostic(err),
	}
}

// safeCommitDiagnostic never quotes error text: it could leak a connection string.
func safeCommitDiagnostic(err error) string {
	if databaseError, ok := errors.AsType[*pgconn.PgError](err); ok {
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
		// errors.Unwrap stops at a join: its first member is the failure.
		if joined, ok := leaf.(interface{ Unwrap() []error }); ok && len(joined.Unwrap()) > 0 {
			next = joined.Unwrap()[0]
		}
		if next == nil {
			break
		}
		leaf = next
	}
	return fmt.Sprintf("%T", leaf)
}

func failureDiagnostic(adapterErr error) string {
	var safe *SafeError
	if errors.As(adapterErr, &safe) && safe != nil && safe.Diagnostic != "" {
		return ": " + safe.Diagnostic
	}
	return ""
}

// attemptContext ends the attempt a shutdown budget before the task deadline: a killed attempt
// persists nothing and retries forever. A short task timeout is clamped, not refused.
func (w *Worker) attemptContext(ctx context.Context) (context.Context, context.CancelFunc, error) {
	deadline, bounded := ctx.Deadline()
	if !bounded {
		attemptCtx, cancel := context.WithTimeout(ctx, w.config.AttemptTimeout)
		return attemptCtx, cancel, nil
	}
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

func (w *Worker) ProcessNext(ctx context.Context) error {
	_, err := w.RunOnce(ctx)
	return err
}

// RetryDelay takes the one-based failure number Retry is about to persist: the base, doubling, capped.
func (w *Worker) RetryDelay(failureCount int) time.Duration {
	delay := w.config.RetryBaseDelay
	for step := 1; step < failureCount; step++ {
		if delay >= w.config.RetryMaximumDelay/2 {
			return w.config.RetryMaximumDelay
		}
		delay *= 2
	}
	return min(delay, w.config.RetryMaximumDelay)
}

// A cancelled attempt is still recorded, detached, on the shutdown budget, or it retries forever.
func (w *Worker) callFailure(parentCtx, attemptCtx context.Context, job Job, adapterErr error) error {
	cancelled := parentCtx.Err() != nil
	switch {
	case errors.Is(attemptCtx.Err(), context.DeadlineExceeded) && !cancelled:
		// Detached: the parent is closest to expiring now, and a SIGTERM mid-write would lose the evidence.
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
				// A shutdown is not the job's fault; a task timeout that outran the attempt's still spends.
				BackPressure: errors.Is(parentCtx.Err(), context.Canceled),
				Cause:        parentCtx.Err(),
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
	if failure.BackPressure {
		// Not a delivery: no attempt is spent, and the wait doubles with the job's deliveries instead.
		delay := w.RetryDelay(int(job.DeliveryCount))
		if err := w.store.Retry(ctx, job, failure, delay); err != nil {
			return err
		}
		// It clears by itself, so it fails no task cycle; last_error and RETRYING keep it visible.
		applog.L().Warn("history backfill retry scheduled, spending no attempt",
			"code", failure.Code, "diagnostic", failure.Diagnostic, "job_id", job.ID,
			"blockchain_id", job.BlockchainID, "delivery", job.DeliveryCount, "retry_in", delay.String())
		return nil
	}
	nextFailureCount := job.AttemptCount + 1
	if failure.Retryable && nextFailureCount < job.MaxAttempts {
		if err := w.store.Retry(ctx, job, failure, w.RetryDelay(nextFailureCount)); err != nil {
			return err
		}
		return fmt.Errorf("history backfill retry scheduled with code %s%s", failure.Code, failureDiagnostic(adapterErr))
	}
	if failure.Retryable {
		// So the job's last_error names the cause, not only the spent budget.
		cause := "its last attempt failed with code " + failure.Code
		if failure.Diagnostic != "" {
			cause += ": " + failure.Diagnostic
		}
		exhausted := SafeError{
			Code:          "history_backfill_attempts_exhausted",
			PublicMessage: "Wallet history synchronization could not be completed.",
			Retryable:     false,
			Diagnostic:    cause,
		}
		if err := w.store.Exhaust(ctx, job, exhausted); err != nil {
			return err
		}
		return fmt.Errorf("history backfill exhausted its retry budget with code %s: %s", exhausted.Code, exhausted.Diagnostic)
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
