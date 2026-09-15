package scan

import (
	"context"
	"errors"
)

// ErrInvalidDrainConfiguration reports a missing runner or work bound.
var ErrInvalidDrainConfiguration = errors.New("invalid canonical live drain configuration")

// ErrInvalidDrainOutcome means a Runner violated Scanner.RunOnce's contract.
var ErrInvalidDrainOutcome = errors.New("invalid canonical live drain outcome")

// ErrStepInterrupted marks a scanner step its context cut short: the node and
// the database were not refused, the step's time ran out. Scanner.RunOnce
// wraps it; Drain reads it as the end of the time budget.
var ErrStepInterrupted = errors.New("canonical scanner step interrupted by its context")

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
	// DrainOutOfTime means the invocation's context ended after at least one
	// step. While the scanner is behind, the time budget ends before the step
	// bound does on most drains; the cut step made no claim about the chain
	// and the next drain carries on, so this is a stop, not a failure. With
	// no step made the cut propagates: a lane that cannot finish one step in
	// its budget is stuck, and that must not read as a successful run.
	DrainOutOfTime DrainDisposition = "out_of_time"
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
			return outOfTime(result, err)
		}

		step, err := runner.RunOnce(ctx)
		if err != nil {
			if errors.Is(err, ErrLeaseUnavailable) {
				result.Disposition = DrainContended
				return result, nil
			}
			if errors.Is(err, ErrStepInterrupted) {
				return outOfTime(result, err)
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

// outOfTime is the end of the time budget: a stop after progress, the error
// itself before any.
func outOfTime(result DrainResult, err error) (DrainResult, error) {
	if result.Steps == 0 {
		return result, err
	}
	result.Disposition = DrainOutOfTime
	return result, nil
}
