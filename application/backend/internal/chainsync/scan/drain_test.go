package scan

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

type scriptedRunnerStep struct {
	result Result
	err    error
}

type scriptedRunner struct {
	steps  []scriptedRunnerStep
	calls  int
	onCall func(int)
}

func (r *scriptedRunner) RunOnce(context.Context) (Result, error) {
	call := r.calls
	r.calls++
	if r.onCall != nil {
		r.onCall(call)
	}
	if call >= len(r.steps) {
		return Result{}, errors.New("unexpected RunOnce call")
	}
	return r.steps[call].result, r.steps[call].err
}

func TestDrainRejectsInvalidConfiguration(t *testing.T) {
	runner := &scriptedRunner{}
	for _, test := range []struct {
		name     string
		runner   Runner
		maxSteps int
	}{
		{name: "nil runner", runner: nil, maxSteps: 1},
		{name: "zero bound", runner: runner, maxSteps: 0},
		{name: "negative bound", runner: runner, maxSteps: -1},
	} {
		t.Run(test.name, func(t *testing.T) {
			result, err := Drain(context.Background(), test.runner, test.maxSteps)
			if !errors.Is(err, ErrInvalidDrainConfiguration) {
				t.Fatalf("expected invalid drain configuration, got result=%+v err=%v", result, err)
			}
		})
	}
	if runner.calls != 0 {
		t.Fatalf("invalid configuration invoked runner %d times", runner.calls)
	}
}

func TestDrainStopsWhenCaughtUpAndCountsNoWorkStep(t *testing.T) {
	runner := &scriptedRunner{steps: []scriptedRunnerStep{
		{result: Result{Outcome: OutcomeBlock, NextPosition: 12}},
		{result: Result{Outcome: OutcomeRewound, NextPosition: 11}},
		{result: Result{Outcome: OutcomeNoWork, NextPosition: 11}},
		{err: errors.New("must not be called")},
	}}

	result, err := Drain(context.Background(), runner, 10)
	if err != nil {
		t.Fatalf("drain: %v", err)
	}
	if result.Disposition != DrainCaughtUp || result.Steps != 3 {
		t.Fatalf("unexpected drain result: %+v", result)
	}
	if result.Last.Outcome != OutcomeNoWork || result.Last.NextPosition != 11 {
		t.Fatalf("terminal result was not retained: %+v", result.Last)
	}
	if runner.calls != 3 {
		t.Fatalf("expected exactly three calls, got %d", runner.calls)
	}
}

// TestDrainContinuesPastASkippedPosition guards the slot-based chains. A skip is
// a committed checkpoint advance, so treating it as an unexpected outcome fails
// the whole drain — on Solana, where an empty slot arrives every few seconds,
// that means the live task errors out permanently within minutes of starting.
func TestDrainContinuesPastASkippedPosition(t *testing.T) {
	runner := &scriptedRunner{steps: []scriptedRunnerStep{
		{result: Result{Outcome: OutcomeSkipped, NextPosition: 11}},
		{result: Result{Outcome: OutcomeBlock, NextPosition: 12}},
		{result: Result{Outcome: OutcomeNoWork, NextPosition: 12}},
	}}

	result, err := Drain(context.Background(), runner, 10)
	if err != nil {
		t.Fatalf("drain over a skipped position: %v", err)
	}
	if result.Disposition != DrainCaughtUp || result.Steps != 3 {
		t.Fatalf("unexpected drain result: %+v", result)
	}
}

func TestDrainYieldsAtLimit(t *testing.T) {
	runner := &scriptedRunner{steps: []scriptedRunnerStep{
		{result: Result{Outcome: OutcomeBlock, NextPosition: 2}},
		{result: Result{Outcome: OutcomeBlock, NextPosition: 3}},
		{err: errors.New("must not be called")},
	}}

	result, err := Drain(context.Background(), runner, 2)
	if err != nil {
		t.Fatalf("drain: %v", err)
	}
	if result.Disposition != DrainLimitReached || result.Steps != 2 || result.Last.NextPosition != 3 {
		t.Fatalf("unexpected bounded result: %+v", result)
	}
	if runner.calls != 2 {
		t.Fatalf("expected bound to cap calls at two, got %d", runner.calls)
	}
}

func TestDrainTreatsLeaseContentionAsBenign(t *testing.T) {
	runner := &scriptedRunner{steps: []scriptedRunnerStep{
		{result: Result{Outcome: OutcomeBlock, NextPosition: 2}},
		{err: fmt.Errorf("replica owns lease: %w", ErrLeaseUnavailable)},
	}}

	result, err := Drain(context.Background(), runner, 4)
	if err != nil {
		t.Fatalf("lease contention must be benign: %v", err)
	}
	if result.Disposition != DrainContended || result.Steps != 1 || result.Last.NextPosition != 2 {
		t.Fatalf("unexpected contention result: %+v", result)
	}
	if runner.calls != 2 {
		t.Fatalf("expected one successful call and one contended call, got %d", runner.calls)
	}
}

func TestDrainPropagatesOperationalErrors(t *testing.T) {
	unknown := errors.New("provider failed")
	for _, test := range []struct {
		name string
		err  error
	}{
		{name: "not provisioned", err: ErrNotProvisioned},
		{name: "halted", err: ErrHalted},
		{name: "unknown", err: unknown},
	} {
		t.Run(test.name, func(t *testing.T) {
			runner := &scriptedRunner{steps: []scriptedRunnerStep{{err: test.err}}}
			result, err := Drain(context.Background(), runner, 3)
			if !errors.Is(err, test.err) {
				t.Fatalf("expected %v, got result=%+v err=%v", test.err, result, err)
			}
			if result.Steps != 0 || runner.calls != 1 {
				t.Fatalf("failed call must not consume a step: result=%+v calls=%d", result, runner.calls)
			}
		})
	}
}

func TestDrainRejectsUnexpectedSuccessfulOutcome(t *testing.T) {
	for _, outcome := range []Outcome{"", OutcomeProvisioned, OutcomeHalted, "future_outcome"} {
		t.Run(string(outcome), func(t *testing.T) {
			runner := &scriptedRunner{steps: []scriptedRunnerStep{{result: Result{Outcome: outcome}}}}
			result, err := Drain(context.Background(), runner, 2)
			if !errors.Is(err, ErrInvalidDrainOutcome) {
				t.Fatalf("expected invalid outcome error, got result=%+v err=%v", result, err)
			}
			if result.Steps != 1 || runner.calls != 1 {
				t.Fatalf("unexpected outcome accounting: result=%+v calls=%d", result, runner.calls)
			}
		})
	}
}

func TestDrainChecksContextBeforeEveryInvocation(t *testing.T) {
	t.Run("already canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		runner := &scriptedRunner{steps: []scriptedRunnerStep{{err: errors.New("must not be called")}}}

		result, err := Drain(ctx, runner, 2)
		if !errors.Is(err, context.Canceled) || result.Steps != 0 || runner.calls != 0 {
			t.Fatalf("unexpected cancellation result: result=%+v calls=%d err=%v", result, runner.calls, err)
		}
	})

	t.Run("canceled between steps", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		runner := &scriptedRunner{
			steps: []scriptedRunnerStep{{result: Result{Outcome: OutcomeBlock, NextPosition: 2}}},
			onCall: func(call int) {
				if call == 0 {
					cancel()
				}
			},
		}

		result, err := Drain(ctx, runner, 2)
		if err != nil || result.Disposition != DrainOutOfTime || result.Steps != 1 || runner.calls != 1 {
			t.Fatalf("unexpected between-step cancellation: result=%+v calls=%d err=%v", result, runner.calls, err)
		}
	})
}

// A live drain runs under a time budget it shares with the node's rate
// limiter, and while the scanner is behind the budget ends before the step
// bound does. The step the budget cuts short made no claim about the chain;
// the drain stops there and the next one carries on. On Sepolia (2026-09-15)
// every such drain was reported as a node failure and the lane read as
// unhealthy while it was catching up.
func TestADrainThatRunsOutOfTimeAfterProgressIsNotAFailure(t *testing.T) {
	runner := &scriptedRunner{steps: []scriptedRunnerStep{
		{result: Result{Outcome: OutcomeBlock, NextPosition: 12}},
		{err: fmt.Errorf("read_heads_failed: %w: %w", ErrStepInterrupted, context.DeadlineExceeded)},
	}}

	result, err := Drain(context.Background(), runner, 5)
	if err != nil || result.Disposition != DrainOutOfTime || result.Steps != 1 || runner.calls != 2 {
		t.Fatalf("out-of-time drain: result=%+v calls=%d err=%v", result, runner.calls, err)
	}
}

// With no progress at all the same cut is a failure: a lane that cannot
// finish one step inside its budget is stuck, and hiding that behind a
// successful run is what the task runner's timeout rule exists to prevent.
func TestADrainCutBeforeItsFirstStepIsAFailure(t *testing.T) {
	cause := fmt.Errorf("read_heads_failed: %w: %w", ErrStepInterrupted, context.DeadlineExceeded)
	runner := &scriptedRunner{steps: []scriptedRunnerStep{{err: cause}}}

	result, err := Drain(context.Background(), runner, 5)
	if !errors.Is(err, ErrStepInterrupted) || result.Steps != 0 {
		t.Fatalf("zero-step cut: result=%+v err=%v", result, err)
	}
}
