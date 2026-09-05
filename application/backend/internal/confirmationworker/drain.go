package confirmationworker

import (
	"context"
	"errors"

	"github.com/google/uuid"
)

// ErrInvalidDrainConfiguration reports a missing processor or work bound.
var ErrInvalidDrainConfiguration = errors.New("invalid confirmation drain configuration")

// Runner is the single-transaction boundary used by Drain; Processor
// implements it. skip lists transactions this cycle already failed on.
type Runner interface {
	ProcessNext(ctx context.Context, blockchainID uuid.UUID, stream string, skip ...uuid.UUID) error
}

// TransactionError is the failure of one claimed transaction's decision, as
// opposed to a failure to reach the database. Drain parks the transaction for
// the rest of its cycle: the claim serves the oldest row first, so one such
// row left in place would block everything behind it forever.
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
	// DrainCaughtUp means the processor found no eligible transaction.
	DrainCaughtUp DrainDisposition = "caught_up"
	// DrainLimitReached means the invocation consumed its work budget.
	DrainLimitReached DrainDisposition = "limit_reached"
)

type DrainResult struct {
	Disposition DrainDisposition
	Processed   int
}

// Drain processes at most maxTransactions independent transactions. A
// TransactionError parks that transaction for the rest of the cycle and is
// returned with the others once the cycle ends; any other error returns at
// once.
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
			return result, errors.Join(failures, err)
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
			return result, errors.Join(failures, err)
		}
		result.Processed++
	}

	result.Disposition = DrainLimitReached
	return result, failures
}
