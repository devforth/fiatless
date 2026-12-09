package scan

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/tasks"
)

var ErrInvalidDrainConfiguration = errors.New("invalid canonical live drain configuration")

var ErrInvalidDrainOutcome = errors.New("invalid canonical live drain outcome")

// The step's time ran out; nothing refused it. Drain treats it as the end of the budget.
var ErrStepInterrupted = errors.New("canonical scanner step interrupted by its context")

type Runner interface {
	RunOnce(context.Context) (Result, error)
}

type DrainDisposition string

const (
	DrainCaughtUp     DrainDisposition = "caught_up"
	DrainContended    DrainDisposition = "contended"
	DrainLimitReached DrainDisposition = "limit_reached"
	// A stop, not a failure; with zero steps the cut propagates, since such a lane is stuck.
	DrainOutOfTime DrainDisposition = "out_of_time"
)

type DrainResult struct {
	Disposition DrainDisposition
	Steps       int
	Last        Result
}

// Stopped by its own step or time budget, not by reaching the head: the next drain need not wait.
func (r DrainResult) StoppedShort() bool {
	return r.Disposition == DrainLimitReached || r.Disposition == DrainOutOfTime
}

// Never provisions or retries a halted scanner; lease contention is tasks.ErrContended before a step, a stop after.
func Drain(ctx context.Context, runner Runner, maxSteps int) (DrainResult, error) {
	return DrainWithin(ctx, runner, maxSteps, 0)
}

// Starts no step once window (zero: none) has passed, so the first step always runs and keeps all of ctx's time.
func DrainWithin(ctx context.Context, runner Runner, maxSteps int, window time.Duration) (DrainResult, error) {
	var result DrainResult
	if runner == nil || maxSteps <= 0 {
		return result, ErrInvalidDrainConfiguration
	}

	started := time.Now()
	for result.Steps < maxSteps {
		if err := ctx.Err(); err != nil {
			return outOfTime(result, err)
		}

		step, err := runner.RunOnce(ctx)
		if err != nil {
			if errors.Is(err, ErrLeaseUnavailable) {
				result.Disposition = DrainContended
				if result.Steps == 0 {
					return result, fmt.Errorf("%w: %w", tasks.ErrContended, err)
				}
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
			// A skip is durable progress past a position that holds no block.
		default:
			return result, errors.Join(ErrInvalidDrainOutcome, errors.New(string(step.Outcome)))
		}
		if window > 0 && time.Since(started) >= window {
			result.Disposition = DrainOutOfTime
			return result, nil
		}
	}

	result.Disposition = DrainLimitReached
	return result, nil
}

func outOfTime(result DrainResult, err error) (DrainResult, error) {
	if result.Steps == 0 {
		return result, err
	}
	result.Disposition = DrainOutOfTime
	return result, nil
}
