package confirmationworker

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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

func TestDrainParksAFailedTransactionAndKeepsGoing(t *testing.T) {
	t.Parallel()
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

	// A parked failure spends budget, so a row failing every call cannot spin the cycle.
	runner = &scriptedRunner{errors: []error{failure, failure, failure}}
	result, err = Drain(context.Background(), runner, uuid.New(), "live", 2)
	if !errors.Is(err, failure) || result.Disposition != DrainLimitReached || runner.calls != 2 {
		t.Fatalf("budgeted failures: result=%+v calls=%d err=%v", result, runner.calls, err)
	}
}

// A write may outlast its run: a run that confirmed something did its work however its time ran out.
func TestDrainCountsARunThatConfirmedAndRanOutOfTimeAsDone(t *testing.T) {
	stuck := &TransactionError{TransactionID: uuid.New(), Err: errors.New("project asset account is closed")}
	for _, test := range []struct {
		name   string
		errors []error
		late   int
		want   error
	}{
		{name: "a write finished after the deadline", errors: []error{nil}, late: 0},
		{name: "the next claim cut by the deadline", errors: []error{nil, context.DeadlineExceeded}, late: 1},
		{name: "the deadline before anything was confirmed", errors: []error{context.DeadlineExceeded}, late: 0,
			want: context.DeadlineExceeded},
		{name: "a parked failure, then the deadline", errors: []error{stuck, nil}, late: 1, want: stuck},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			runner := &scriptedRunner{errors: test.errors, onCall: func(call int) {
				if call == test.late {
					<-ctx.Done()
				}
			}}
			result, err := Drain(ctx, runner, uuid.New(), "live", 10)
			if test.want == nil && (err != nil || result.Disposition != DrainOutOfTime) {
				t.Fatalf("result=%+v err=%v, want the run done and out of time", result, err)
			}
			if test.want != nil && !errors.Is(err, test.want) {
				t.Fatalf("result=%+v err=%v, want %v", result, err, test.want)
			}
		})
	}
}

// Claims go oldest first, so a lane that waited out its cycle after a full run held honest payments behind dust.
func TestTheConfirmationTaskRunsAgainAtOnceOnlyWhileItsRunsFillUp(t *testing.T) {
	for _, test := range []struct {
		name   string
		errors []error
		late   int
		again  bool
	}{
		{name: "a run that reached its limit", errors: []error{nil, nil}, late: -1, again: true},
		{name: "a run that confirmed and ran out of time", errors: []error{nil}, late: 0, again: true},
		{name: "a run that caught up", errors: []error{nil, ErrNoTransaction}, late: -1},
	} {
		t.Run(test.name, func(t *testing.T) {
			var ctx context.Context
			runner := &scriptedRunner{errors: test.errors, onCall: func(call int) {
				if call == test.late {
					<-ctx.Done()
				}
			}}
			task := DrainTask("confirmation", 50*time.Millisecond, time.Hour, runner, uuid.New(), "live", 2)
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(context.Background(), task.Timeout)
			defer cancel()
			if err := task.Do(ctx); err != nil || task.Again() != test.again {
				t.Fatalf("err=%v again=%t, want no error and again=%t", err, task.Again(), test.again)
			}
		})
	}
}

func TestDrainChecksContextBeforeEveryInvocation(t *testing.T) {
	t.Parallel()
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
