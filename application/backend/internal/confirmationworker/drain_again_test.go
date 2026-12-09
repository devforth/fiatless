package confirmationworker

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/go-co-op/gocron/v2"
	"github.com/google/uuid"

	"github.com/devforth/fiatless/application/backend/internal/tasks"
)

// A backlog behind the oldest transaction, which fails every claim, as a row its write refuses would.
type poisonedBacklog struct {
	mu      sync.Mutex
	backlog int
	runs    int
	poison  uuid.UUID
}

func (r *poisonedBacklog) ProcessNext(_ context.Context, _ uuid.UUID, _ string, skip ...uuid.UUID) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(skip) == 0 {
		r.runs++
		return &TransactionError{TransactionID: r.poison, Err: errors.New("a refused write")}
	}
	if r.backlog == 0 {
		return ErrNoTransaction
	}
	r.backlog--
	return nil
}

func (r *poisonedBacklog) state() (backlog, runs int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.backlog, r.runs
}

// R26-SCALE-AGAIN-ERR: one transaction that fails every claim does not hold the lane to a run per cycle: the runs that
// confirmed something behind it start again at once, as the scheduler drives them.
func TestAParkedTransactionDoesNotStopTheConfirmationTaskRunningAgain(t *testing.T) {
	t.Parallel()
	runner := &poisonedBacklog{backlog: 40, poison: uuid.New()}
	task := DrainTask("confirmation-again", 10*time.Second, time.Hour, runner, uuid.New(), "live", 5)
	scheduler, err := gocron.NewScheduler()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = scheduler.Shutdown() })
	if err := tasks.Schedule(scheduler, nil, task); err != nil {
		t.Fatal(err)
	}
	scheduler.Start()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if _, runs := runner.state(); runs >= 11 {
			break
		}
	}
	time.Sleep(100 * time.Millisecond)
	// Four confirmed and the poison parked a run, then the run that caught up waits out its cycle.
	if backlog, runs := runner.state(); backlog != 0 || runs != 11 {
		t.Fatalf("%d of 40 left after %d runs inside a one-hour cycle, want 0 after 11", backlog, runs)
	}
}

// A run whose every claim failed confirmed nothing: it waits out its cycle rather than fail again at once.
func TestARunThatOnlyParkedWaitsOutItsCycle(t *testing.T) {
	t.Parallel()
	stuck := &TransactionError{TransactionID: uuid.New(), Err: errors.New("a refused write")}
	other := &TransactionError{TransactionID: uuid.New(), Err: errors.New("a refused write")}
	for _, test := range []struct {
		name   string
		errors []error
		again  bool
	}{
		{name: "a parked failure, then the limit", errors: []error{stuck, nil}, again: true},
		{name: "every claim parked", errors: []error{stuck, other}},
	} {
		t.Run(test.name, func(t *testing.T) {
			task := DrainTask("confirmation", time.Second, time.Hour, &scriptedRunner{errors: test.errors}, uuid.New(),
				"live", 2)
			if err := task.Do(context.Background()); !errors.Is(err, stuck) || task.Again() != test.again ||
				!task.AgainAfterFailure {
				t.Fatalf("err=%v again=%t after failure=%t, want the parked failure and again=%t", err, task.Again(),
					task.AgainAfterFailure, test.again)
			}
		})
	}
}

// A run that panics after one that filled its limit waits out its cycle: the runner recovers the panic and asks Again,
// so the earlier run's flag, kept, would run a transaction that panics again at once, in a loop.
func TestARunThatPanicsAfterAFullOneWaitsOutItsCycle(t *testing.T) {
	t.Parallel()
	runner := &scriptedRunner{errors: []error{nil, nil}}
	task := DrainTask("confirmation", time.Second, time.Hour, runner, uuid.New(), "live", 2)
	if err := task.Do(context.Background()); err != nil || !task.Again() {
		t.Fatalf("premise: a run that filled its limit = %v, again=%t", err, task.Again())
	}
	runner.onCall = func(int) { panic("a transaction the processor cannot read") }
	func() {
		defer func() { _ = recover() }()
		_ = task.Do(context.Background())
	}()
	if task.Again() {
		t.Fatal("a run that panicked after a full one asks to run again at once")
	}
}
