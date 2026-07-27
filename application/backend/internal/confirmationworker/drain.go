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
type Runner interface {
	ProcessNext(context.Context, uuid.UUID, string) error
}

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
// ErrNoTransaction sentinel is normal caught-up state; all operational errors
// are returned to the scheduler unchanged.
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

	for result.Processed < maxTransactions {
		if err := ctx.Err(); err != nil {
			return result, err
		}

		err := runner.ProcessNext(ctx, blockchainID, checkpointStream)
		if err != nil {
			if errors.Is(err, ErrNoTransaction) {
				result.Disposition = DrainCaughtUp
				return result, nil
			}
			return result, err
		}
		result.Processed++
	}

	result.Disposition = DrainLimitReached
	return result, nil
}
