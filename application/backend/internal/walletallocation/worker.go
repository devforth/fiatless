package walletallocation

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"

	"fiatless/internal/applog"
)

type Worker struct {
	store    Store
	registry *Registry
	config   Config
	owner    string
}

func NewWorker(store Store, registry *Registry, config Config) (*Worker, error) {
	if store == nil || registry == nil {
		return nil, errors.New("deposit wallet worker requires a store and allocator registry")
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
		return nil, errors.New("deposit wallet worker id exceeds 255 characters")
	}
	return &Worker{
		store: store, registry: registry, config: config,
		owner: owner,
	}, nil
}

func (w *Worker) Config() Config { return w.config }

func (w *Worker) handleFailure(ctx context.Context, job Job, allocationErr error) error {
	failure := normalizeFailure(allocationErr)
	if failure.BackPressure {
		// Retry gives the attempt back; a wait that clears by itself fails no task cycle.
		if err := w.store.Retry(ctx, job, failure, w.RetryDelay(job.AttemptCount)); err != nil {
			return err
		}
		applog.L().Warn("deposit wallet allocation waits, spending no attempt", "code", failure.Code,
			"reason", failure.PublicMessage, "wallet_id", job.ID, "network_id", job.BlockchainID, "attempt", job.AttemptCount)
		return nil
	}
	if failure.Retryable && job.AttemptCount < job.MaxAttempts {
		if err := w.store.Retry(ctx, job, failure, w.RetryDelay(job.AttemptCount)); err != nil {
			return err
		}
		return fmt.Errorf("deposit wallet allocation retry scheduled with code %s", failure.Code)
	}
	if failure.Retryable {
		failure = SafeError{
			Code: "wallet_allocation_attempts_exhausted", PublicMessage: "Wallet allocation could not be completed.",
			Retryable: false, Cause: allocationErr,
		}
	}
	if err := w.store.Fail(ctx, job, failure); err != nil {
		return err
	}
	return fmt.Errorf("deposit wallet allocation failed permanently with code %s", failure.Code)
}

// A persisted retry or failure returns (true, err) so the task log carries the safe cause.
func (w *Worker) RunOnce(ctx context.Context) (bool, error) {
	if w == nil || ctx == nil {
		return false, errors.New("invalid deposit wallet allocation worker")
	}
	networkIDs := w.registry.NetworkIDs()
	if len(networkIDs) == 0 {
		return false, nil
	}

	job, err := w.store.Claim(ctx, w.owner, networkIDs, w.config.LeaseDuration)
	if errors.Is(err, ErrNoJob) {
		return w.store.FinalizeExhausted(ctx, networkIDs)
	}
	if err != nil {
		return false, err
	}
	if job == nil {
		return false, nil
	}

	allocator, ok := w.registry.Allocator(job.BlockchainID)
	if !ok {
		return true, w.handleFailure(ctx, *job, &SafeError{
			Code:          "wallet_network_unavailable",
			PublicMessage: "Wallet allocation is not available for this network.",
			Retryable:     false,
		})
	}

	// The heartbeat keeps the lease alive indefinitely, so the attempt needs its own bound.
	attemptCtx, cancel := context.WithTimeout(ctx, w.config.AttemptTimeout)
	defer cancel()

	allocation, allocationErr, heartbeatErr := w.allocateWithHeartbeat(
		attemptCtx, *job, allocator,
	)
	// A lost heartbeat first: the lease may already belong to another replica.
	if heartbeatErr != nil {
		return true, w.handleFailure(ctx, *job, heartbeatErr)
	}
	if allocationErr != nil {
		return true, w.handleFailure(ctx, *job, allocationErr)
	}
	if err := w.store.Complete(ctx, *job, allocation); err != nil {
		return true, w.handleFailure(ctx, *job, err)
	}
	return true, nil
}

func (w *Worker) ProcessNext(ctx context.Context) error {
	_, err := w.RunOnce(ctx)
	return err
}

func (w *Worker) RetryDelay(attempt int) time.Duration {
	return RetryDelay(attempt, w.config.RetryBaseDelay, w.config.RetryMaximumDelay)
}

func RetryDelay(attempt int, base, maximum time.Duration) time.Duration {
	if attempt <= 1 {
		return base
	}
	delay := base
	for step := 1; step < attempt; step++ {
		if delay >= maximum/2 {
			return maximum
		}
		delay *= 2
	}
	if delay > maximum {
		return maximum
	}
	return delay
}

func (w *Worker) allocateWithHeartbeat(ctx context.Context, job Job, allocator *ManagerAllocator) (Allocation, error, error) {
	allocationCtx, cancel := context.WithCancel(ctx)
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
			case <-allocationCtx.Done():
				heartbeatDone <- nil
				return
			case <-ticker.C:
				if err := w.store.Heartbeat(
					allocationCtx, job, w.config.LeaseDuration,
				); err != nil {
					cancel()
					heartbeatDone <- err
					return
				}
			}
		}
	}()

	allocation, err := allocator.Allocate(allocationCtx, job)
	close(stopHeartbeat)
	heartbeatErr := <-heartbeatDone
	return allocation, err, heartbeatErr
}
