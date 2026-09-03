package confirmationworker

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
)

type scriptedRunner struct {
	errors       []error
	calls        int
	blockchainID uuid.UUID
	stream       string
	skips        [][]uuid.UUID
	onCall       func(int)
}

func (r *scriptedRunner) ProcessNext(_ context.Context, blockchainID uuid.UUID, stream string, skip ...uuid.UUID) error {
	call := r.calls
	r.calls++
	r.blockchainID = blockchainID
	r.stream = stream
	r.skips = append(r.skips, append([]uuid.UUID(nil), skip...))
	if r.onCall != nil {
		r.onCall(call)
	}
	if call >= len(r.errors) {
		return errors.New("unexpected ProcessNext call")
	}
	return r.errors[call]
}

func TestDrainRejectsInvalidConfiguration(t *testing.T) {
	runner := &scriptedRunner{}
	for _, test := range []struct {
		name            string
		runner          Runner
		maxTransactions int
	}{
		{name: "nil runner", runner: nil, maxTransactions: 1},
		{name: "zero bound", runner: runner, maxTransactions: 0},
		{name: "negative bound", runner: runner, maxTransactions: -1},
	} {
		t.Run(test.name, func(t *testing.T) {
			result, err := Drain(context.Background(), test.runner, uuid.New(), "live", test.maxTransactions)
			if !errors.Is(err, ErrInvalidDrainConfiguration) {
				t.Fatalf("expected invalid drain configuration, got result=%+v err=%v", result, err)
			}
		})
	}
	if runner.calls != 0 {
		t.Fatalf("invalid configuration invoked runner %d times", runner.calls)
	}
}

func TestDrainStopsWhenCaughtUp(t *testing.T) {
	blockchainID := uuid.New()
	runner := &scriptedRunner{errors: []error{nil, nil, fmt.Errorf("queue empty: %w", ErrNoTransaction), errors.New("must not be called")}}

	result, err := Drain(context.Background(), runner, blockchainID, "live:evm:canonical:v1", 10)
	if err != nil {
		t.Fatalf("drain: %v", err)
	}
	if result.Disposition != DrainCaughtUp || result.Processed != 2 {
		t.Fatalf("unexpected caught-up result: %+v", result)
	}
	if runner.calls != 3 {
		t.Fatalf("expected two processed calls and one caught-up call, got %d", runner.calls)
	}
	if runner.blockchainID != blockchainID || runner.stream != "live:evm:canonical:v1" {
		t.Fatalf("processor arguments were not preserved: chain=%s stream=%q", runner.blockchainID, runner.stream)
	}
}

func TestDrainYieldsAtLimit(t *testing.T) {
	runner := &scriptedRunner{errors: []error{nil, nil, errors.New("must not be called")}}

	result, err := Drain(context.Background(), runner, uuid.New(), "live", 2)
	if err != nil {
		t.Fatalf("drain: %v", err)
	}
	if result.Disposition != DrainLimitReached || result.Processed != 2 {
		t.Fatalf("unexpected bounded result: %+v", result)
	}
	if runner.calls != 2 {
		t.Fatalf("expected bound to cap calls at two, got %d", runner.calls)
	}
}

func TestDrainPropagatesOperationalError(t *testing.T) {
	operationalErr := errors.New("database unavailable")
	runner := &scriptedRunner{errors: []error{nil, operationalErr}}

	result, err := Drain(context.Background(), runner, uuid.New(), "live", 4)
	if !errors.Is(err, operationalErr) {
		t.Fatalf("expected operational error, got result=%+v err=%v", result, err)
	}
	if result.Processed != 1 || runner.calls != 2 {
		t.Fatalf("failed call must not consume work: result=%+v calls=%d", result, runner.calls)
	}
}

// A transaction whose decision fails is parked for the rest of the cycle: the
// runner is told not to claim it again, the cycle carries on, and the failure
// still reaches the scheduler once the cycle ends.
func TestDrainParksAFailedTransactionAndKeepsGoing(t *testing.T) {
	stuck := uuid.New()
	failure := &TransactionError{TransactionID: stuck, Err: errors.New("project asset account is closed")}
	runner := &scriptedRunner{errors: []error{failure, nil, ErrNoTransaction}}

	result, err := Drain(context.Background(), runner, uuid.New(), "live", 10)
	if !errors.Is(err, failure) {
		t.Fatalf("parked failure must be reported at the end, got %v", err)
	}
	if result.Disposition != DrainCaughtUp || result.Processed != 1 || runner.calls != 3 {
		t.Fatalf("cycle after the failure: result=%+v calls=%d", result, runner.calls)
	}
	if len(runner.skips[0]) != 0 || len(runner.skips[1]) != 1 || runner.skips[1][0] != stuck ||
		len(runner.skips[2]) != 1 || runner.skips[2][0] != stuck {
		t.Fatalf("skip lists per call = %v, want the stuck id on every call after the failure", runner.skips)
	}

	// A parked failure spends budget, so a row that fails on every call cannot
	// spin the cycle.
	runner = &scriptedRunner{errors: []error{failure, failure, failure}}
	result, err = Drain(context.Background(), runner, uuid.New(), "live", 2)
	if !errors.Is(err, failure) || result.Disposition != DrainLimitReached || runner.calls != 2 {
		t.Fatalf("budgeted failures: result=%+v calls=%d err=%v", result, runner.calls, err)
	}
}

func TestDrainChecksContextBeforeEveryInvocation(t *testing.T) {
	t.Run("already canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		runner := &scriptedRunner{errors: []error{errors.New("must not be called")}}

		result, err := Drain(ctx, runner, uuid.New(), "live", 2)
		if !errors.Is(err, context.Canceled) || result.Processed != 0 || runner.calls != 0 {
			t.Fatalf("unexpected cancellation result: result=%+v calls=%d err=%v", result, runner.calls, err)
		}
	})

	t.Run("canceled between transactions", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		runner := &scriptedRunner{
			errors: []error{nil},
			onCall: func(call int) {
				if call == 0 {
					cancel()
				}
			},
		}

		result, err := Drain(ctx, runner, uuid.New(), "live", 2)
		if !errors.Is(err, context.Canceled) || result.Processed != 1 || runner.calls != 1 {
			t.Fatalf("unexpected between-transaction cancellation: result=%+v calls=%d err=%v", result, runner.calls, err)
		}
	})
}
