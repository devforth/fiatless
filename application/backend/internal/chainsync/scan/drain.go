package scan

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"
	"github.com/devforth/fiatless/application/backend/internal/tasks"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const nameCutRunTimeout = 5 * time.Second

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

// Names a node wait on the checkpoint of a run its own time cut, whose step marked nothing (Scanner.fail); the next
// committed step clears it. Only on a checkpoint the cut left as it was: no replica holds it since, no step committed
// during the run (an elapsed time, so no clock is compared), and it carries no name but one of own, the caller's.
func NameCutRun(ctx context.Context, db *gorm.DB, blockchainID uuid.UUID, stream, reason string, own []string,
	run time.Duration) error {
	write, cancel := context.WithTimeout(context.WithoutCancel(ctx), nameCutRunTimeout)
	defer cancel()
	if err := db.WithContext(write).Exec(`
		UPDATE chain_sync_checkpoints SET last_error = ?, updated_at = CURRENT_TIMESTAMP
		 WHERE blockchain_id = ? AND stream = ? AND halted_at IS NULL AND lease_owner IS NULL
		   AND (last_error IS NULL OR last_error = ANY (?::text[])) AND last_error IS DISTINCT FROM ?
		   AND (last_successful_scan_at IS NULL OR
		        last_successful_scan_at < CURRENT_TIMESTAMP - ? * INTERVAL '1 microsecond')`,
		reason, blockchainID, stream, sqlfrag.TextArray(own), reason, run.Microseconds()).Error; err != nil {
		return fmt.Errorf("name the slow node on the checkpoint: %w", err)
	}
	return nil
}
