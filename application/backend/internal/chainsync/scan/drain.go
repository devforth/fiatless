package scan

import (
	"context"
	"errors"
)

// ErrInvalidDrainConfiguration reports a missing runner or work bound.
var ErrInvalidDrainConfiguration = errors.New("invalid canonical live drain configuration")

// ErrInvalidDrainOutcome means a Runner violated Scanner.RunOnce's contract.
var ErrInvalidDrainOutcome = errors.New("invalid canonical live drain outcome")

// Runner is the single-delivery boundary used by Drain; Scanner implements it.
type Runner interface {
	RunOnce(context.Context) (Result, error)
}

type DrainDisposition string

const (
	// DrainCaughtUp means a verified no-work result was observed.
	DrainCaughtUp DrainDisposition = "caught_up"
	// DrainContended means another replica owns the durable scanner lease.
	DrainContended DrainDisposition = "contended"
	// DrainLimitReached means the invocation consumed its work budget.
	DrainLimitReached DrainDisposition = "limit_reached"
)

// DrainResult describes why a bounded invocation stopped. Steps counts every
// successful RunOnce call, including the terminal no-work observation.
type DrainResult struct {
	Disposition DrainDisposition
	Steps       int
	Last        Result
}

// Drain runs at most maxSteps independent scanner deliveries. It never
// provisions or retries a halted scanner; lease contention is a successful,
// observable stop.
func Drain(ctx context.Context, runner Runner, maxSteps int) (DrainResult, error) {
	var result DrainResult
	if runner == nil || maxSteps <= 0 {
		return result, ErrInvalidDrainConfiguration
	}

	for result.Steps < maxSteps {
		if err := ctx.Err(); err != nil {
			return result, err
		}

		step, err := runner.RunOnce(ctx)
		if err != nil {
			if errors.Is(err, ErrLeaseUnavailable) {
				result.Disposition = DrainContended
				return result, nil
			}
			return result, err
		}

		result.Steps++
		result.Last = step
		switch step.Outcome {
		case OutcomeNoWork:
			result.Disposition = DrainCaughtUp
			return result, nil
		case OutcomeBlock, OutcomeRewound, OutcomeSkipped:
			// OutcomeSkipped is durable progress past a position that permanently
			// holds no block, not an anomaly.
		default:
			return result, errors.Join(ErrInvalidDrainOutcome, errors.New(string(step.Outcome)))
		}
	}

	result.Disposition = DrainLimitReached
	return result, nil
}
