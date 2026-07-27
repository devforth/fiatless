package scan

import (
	"context"
	"errors"
)

// ErrInvalidDrainConfiguration reports a programmer or composition error. A
// drain must have both a runner and a positive per-invocation work bound.
var ErrInvalidDrainConfiguration = errors.New("invalid canonical live drain configuration")

// ErrInvalidDrainOutcome means a Runner violated Scanner.RunOnce's contract.
// Provisioned and halted states are never successful drain deliveries.
var ErrInvalidDrainOutcome = errors.New("invalid canonical live drain outcome")

// Runner is the single-delivery boundary used by Drain. Scanner implements
// Runner; keeping the loop outside Scanner preserves its one-transaction,
// one-checkpoint-transition contract.
type Runner interface {
	RunOnce(context.Context) (Result, error)
}

type DrainDisposition string

const (
	// DrainCaughtUp means a verified no-work result was observed.
	DrainCaughtUp DrainDisposition = "caught_up"
	// DrainContended means another replica owns the durable scanner lease.
	DrainContended DrainDisposition = "contended"
	// DrainLimitReached means the invocation consumed its configured work
	// budget and should yield to the scheduler.
	DrainLimitReached DrainDisposition = "limit_reached"
)

// DrainResult describes why a bounded invocation stopped. Steps counts every
// successful RunOnce call, including the terminal no-work observation.
type DrainResult struct {
	Disposition DrainDisposition
	Steps       int
	Last        Result
}

// Drain runs at most maxSteps independent scanner deliveries. It deliberately
// does not provision or retry a halted scanner: those states require explicit
// operator/composition handling. Lease contention is expected in a
// multi-replica deployment and is therefore a successful, observable stop.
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
			// Continue until caught up or the work budget is consumed.
			//
			// OutcomeSkipped is durable progress, not an anomaly: the scanner
			// committed a checkpoint advance past a position that permanently
			// holds no block. Omitting it here fell through to the default arm
			// and failed the whole drain with ErrInvalidDrainOutcome, which on a
			// slot-based chain means the live task errors out on the first
			// skipped slot — for Solana, within minutes of starting, forever.
		default:
			return result, errors.Join(ErrInvalidDrainOutcome, errors.New(string(step.Outcome)))
		}
	}

	result.Disposition = DrainLimitReached
	return result, nil
}
