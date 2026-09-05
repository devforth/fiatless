package walletallocation

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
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

// Config is the resolved configuration the worker runs on: the composition
// root reads its cadence and attempt budget from here, never from the
// environment-loaded value whose timings are still zero.
func (w *Worker) Config() Config { return w.config }

func (w *Worker) handleFailure(ctx context.Context, job Job, allocationErr error) error {
	failure := normalizeFailure(allocationErr)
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

// RunOnce claims one ready allocation job and drives it to a terminal state,
// reporting whether it processed anything.
//
// An empty queue is (false, nil). A job that ended in a persisted retry or a
// persisted failure is (true, err): the durable state is already correct, and
// the error exists only so the task log carries the safe cause.
//
// When nothing is claimable the worker still reaps: a replica that crashed
// holding the lease on a final attempt leaves a row no Claim can take, because
// its attempts are already spent. FinalizeExhausted is what moves that row to
// its terminal state instead of stranding it forever.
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

	// Claim is scoped to the registry's networks, so a missing allocator means
	// the registry changed under us. Fail closed rather than allocate blind.
	allocator, ok := w.registry.Allocator(job.BlockchainID)
	if !ok {
		return true, w.handleFailure(ctx, *job, &SafeError{
			Code:          "wallet_network_unavailable",
			PublicMessage: "Wallet allocation is not available for this network.",
			Retryable:     false,
		})
	}

	// The attempt is bounded independently of the lease: the heartbeat keeps
	// the lease alive for as long as the adapter runs, so without this an
	// adapter that never returns would hold the job forever.
	attemptCtx, cancel := context.WithTimeout(ctx, w.config.AttemptTimeout)
	defer cancel()

	allocation, allocationErr, heartbeatErr := w.allocateWithHeartbeat(
		attemptCtx, *job, allocator,
	)
	// A lost heartbeat is reported first: the lease may already belong to
	// another replica, so nothing this attempt produced can be trusted.
	if heartbeatErr != nil {
		return true, w.handleFailure(ctx, *job, heartbeatErr)
	}
	if allocationErr != nil {
		return true, w.handleFailure(ctx, *job, allocationErr)
	}
	// Completion re-proves the lease and the pinned asset inside its own
	// transaction, so a refusal here is an ordinary attempt failure.
	if err := w.store.Complete(ctx, *job, allocation); err != nil {
		return true, w.handleFailure(ctx, *job, err)
	}
	return true, nil
}

// ProcessNext adapts RunOnce to the background task signature. An empty queue
// is success; a persisted retry/failure still returns its cause for structured
// task logs while the durable state remains authoritative.
func (w *Worker) ProcessNext(ctx context.Context) error {
	_, err := w.RunOnce(ctx)
	return err
}

func (w *Worker) RetryDelay(attempt int) time.Duration {
	if attempt <= 1 {
		return w.config.RetryBaseDelay
	}
	delay := w.config.RetryBaseDelay
	for step := 1; step < attempt; step++ {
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

func (w *Worker) allocateWithHeartbeat(ctx context.Context, job Job, allocator Allocator) (Allocation, error, error) {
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
