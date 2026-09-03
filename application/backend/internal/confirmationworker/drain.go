package confirmationworker

import (
	"context"
	"errors"

	"github.com/google/uuid"
)

// ErrInvalidDrainConfiguration reports a programmer or composition error. A
// confirmation drain needs a processor and a positive per-invocation bound.
var ErrInvalidDrainConfiguration = errors.New("invalid confirmation drain configuration")

// Runner is the single-transaction boundary used by Drain. Processor
// implements Runner and retains ownership of its independent DB transaction.
// skip lists transactions this cycle has already failed on; the runner must
// not claim them again.
type Runner interface {
	ProcessNext(ctx context.Context, blockchainID uuid.UUID, stream string, skip ...uuid.UUID) error
}

// TransactionError is the failure of one claimed transaction's decision — a
// closed project account, events that no longer match — as opposed to a
// failure to reach the database at all. Drain parks the transaction for the
// rest of its cycle and moves on, because the claim serves the oldest row
// first: left in place, one such row is claimed first on every cycle and
// nothing behind it is ever confirmed.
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
	// DrainLimitReached means the invocation consumed its configured work
	// budget and should yield to the scheduler.
	DrainLimitReached DrainDisposition = "limit_reached"
)

type DrainResult struct {
	Disposition DrainDisposition
	Processed   int
}

// Drain processes at most maxTransactions independent transactions. The
// ErrNoTransaction sentinel is normal caught-up state. A TransactionError
// parks that transaction for the rest of the cycle and counts against the
// budget; the parked failures are returned together once the cycle ends, so
// the scheduler still sees them. Any other error is returned at once.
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
