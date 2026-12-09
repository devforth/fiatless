package confirmationworker

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/devforth/fiatless/application/backend/internal/tasks"
)

var ErrInvalidDrainConfiguration = errors.New("invalid confirmation drain configuration")

// skip lists transactions this cycle already failed on.
type Runner interface {
	ProcessNext(ctx context.Context, blockchainID uuid.UUID, stream string, skip ...uuid.UUID) error
}

// Parked for the rest of the cycle: the claim serves oldest first, so one bad row would block all behind it.
type TransactionError struct {
	TransactionID uuid.UUID
	Err           error
}

func (e *TransactionError) Error() string {
	return "chain transaction " + e.TransactionID.String() + ": " + e.Err.Error()
}

func (e *TransactionError) Unwrap() error { return e.Err }

type DrainDisposition string

const (
	DrainCaughtUp     DrainDisposition = "caught_up"
	DrainLimitReached DrainDisposition = "limit_reached"
	DrainOutOfTime    DrainDisposition = "out_of_time"
)

type DrainResult struct {
	Disposition DrainDisposition
	Processed   int
}

// TransactionErrors are collected and returned at the end; any other error returns at once.
func Drain(
	ctx context.Context,
	runner Runner,
	blockchainID uuid.UUID,
	checkpointStream string,
	maxTransactions int,
) (DrainResult, error) {
	var result DrainResult
	if runner == nil || maxTransactions <= 0 {
		return result, ErrInvalidDrainConfiguration
	}

	var parked []uuid.UUID
	var failures error
	for result.Processed+len(parked) < maxTransactions {
		if err := ctx.Err(); err != nil {
			return outOfTime(ctx, result, failures, err)
		}

		err := runner.ProcessNext(ctx, blockchainID, checkpointStream, parked...)
		if err != nil {
			var failure *TransactionError
			if errors.As(err, &failure) {
				parked = append(parked, failure.TransactionID)
				failures = errors.Join(failures, err)
				continue
			}
			if errors.Is(err, ErrNoTransaction) {
				result.Disposition = DrainCaughtUp
				return result, failures
			}
			return outOfTime(ctx, result, failures, err)
		}
		result.Processed++
	}

	result.Disposition = DrainLimitReached
	return result, failures
}

// Runs again at once after a run that confirmed something and filled its limit or its time, whatever it parked: claims
// go oldest first, so a fixed amount per cycle would hold every honest payment behind an outsider's dust.
func DrainTask(
	name string,
	timeout, cycle time.Duration,
	runner Runner,
	blockchainID uuid.UUID,
	checkpointStream string,
	maxTransactions int,
) tasks.Task {
	var behind atomic.Bool
	return tasks.Task{
		Name: name, Timeout: timeout, CycleDelay: &cycle,
		Do: func(ctx context.Context) error {
			// Cleared first: the runner recovers a panic and asks Again, so a flag kept from the last run would loop it.
			behind.Store(false)
			result, err := Drain(ctx, runner, blockchainID, checkpointStream, maxTransactions)
			behind.Store(result.Processed > 0 &&
				(result.Disposition == DrainLimitReached || result.Disposition == DrainOutOfTime))
			return err
		},
		Again: behind.Load, AgainAfterFailure: true,
	}
}

// A run that confirmed something and then ran out of time, its last claim cut included, did its work.
func outOfTime(ctx context.Context, result DrainResult, failures, err error) (DrainResult, error) {
	if result.Processed == 0 || !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return result, errors.Join(failures, err)
	}
	result.Disposition = DrainOutOfTime
	return result, failures
}
