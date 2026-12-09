package scan

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/tasks"
)

// A block whose read takes this long, unless the read's context ends first.
func slowRead(fixture scannerFixture, position uint64, took time.Duration) {
	fixture.source.blockHook = func(ctx context.Context, asked uint64) error {
		if asked != position {
			return nil
		}
		select {
		case <-time.After(took):
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func readWithinLease(t *testing.T, fixture scannerFixture, within bool) *Scanner[testObservation] {
	t.Helper()
	config := fixture.config
	config.ReadWithinLease = within
	scanner, err := NewScanner[testObservation](fixture.db, fixture.source, fixture.decoder, fixture.writer, config)
	if err != nil {
		t.Fatal(err)
	}
	return scanner
}

// A block is read whole before its decode failure is told, so a fork's block carrying a transaction this
// decoder refuses is rewound as a fork, not failed every cycle as undecodable.
func TestAForkedBlockWithAnUndecodableTransactionIsRewoundNotFailed(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	hash1, hash2 := testHash(1), testHash(2)
	fixture.source.setBlock(emptyBlock(2, hash2, hash1))
	fixture.source.setHeads(2, hash2)
	if _, err := fixture.scanner.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	newHash2, newHash3 := testHash(22), testHash(33)
	fixture.source.setBlock(emptyBlock(2, newHash2, hash1))
	forked := emptyBlock(3, newHash3, newHash2)
	forked.Observations = []testObservation{{BlockHash: newHash3, BlockNumber: 3}}
	fixture.source.setBlock(forked)
	fixture.source.setHeads(3, newHash3)
	if _, err := fixture.decoder.Decode(forked.Observations[0]); err == nil {
		t.Fatal("premise: the decoder reads a transaction without a hash")
	}

	result, err := fixture.scanner.RunOnce(context.Background())
	if err != nil || result.Outcome != OutcomeRewound || result.NextPosition != 2 {
		t.Fatalf("a fork's block with an undecodable transaction = %+v, %v; want the fork rewound to 2", result, err)
	}
}

// A block the protocol allows to take longer than a run is read inside the lease, as its write is; without
// that, every run would cut it, and the chain would stop there for good.
func TestABlockSlowerThanTheRunIsReadInsideTheLease(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	hash2 := testHash(2)
	fixture.source.setHeads(2, hash2)
	fixture.source.setBlock(transferBlock(2, hash2, testHash(1), testHash(202)))
	slowRead(fixture, 2, 300*time.Millisecond)
	run := func(scanner *Scanner[testObservation]) (Result, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		return scanner.RunOnce(ctx)
	}

	if _, err := run(readWithinLease(t, fixture, false)); !errors.Is(err, ErrStepInterrupted) {
		t.Fatalf("premise: a read longer than the run with the read held to it = %v, want it interrupted", err)
	}
	result, err := run(readWithinLease(t, fixture, true))
	if err != nil || result.Outcome != OutcomeBlock || result.NextPosition != 3 {
		t.Fatalf("a read longer than the run inside the lease = %+v, %v; want block 2 committed", result, err)
	}
}

// The lease, not the run, bounds it, and a shutdown still stops it.
func TestAReadInsideTheLeaseStopsAtTheLeaseOrAShutdown(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	hash2 := testHash(2)
	fixture.source.setHeads(2, hash2)
	fixture.source.setBlock(emptyBlock(2, hash2, testHash(1)))
	slowRead(fixture, 2, time.Hour)
	config := fixture.config
	config.ReadWithinLease, config.LeaseDuration, config.CleanupTimeout = true, 600*time.Millisecond, 100*time.Millisecond
	scanner, err := NewScanner[testObservation](fixture.db, fixture.source, fixture.decoder, fixture.writer, config)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	started := time.Now()
	if _, err := scanner.RunOnce(ctx); !errors.Is(err, ErrStepInterrupted) || time.Since(started) > 2*time.Second {
		t.Fatalf("a read past the lease = %v after %s, want it interrupted at the lease", err, time.Since(started))
	}

	// The run would end at 200 ms and the lease at 500: a shutdown at 100 stops the read there.
	shutdown, stop := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer stop()
	go func() { time.Sleep(100 * time.Millisecond); stop() }()
	started = time.Now()
	if _, err := scanner.RunOnce(shutdown); !errors.Is(err, context.Canceled) || time.Since(started) > 180*time.Millisecond {
		t.Fatalf("a shutdown during a read inside the lease = %v after %s, want it stopped", err, time.Since(started))
	}
	if checkpoint := fixture.checkpoint(t); checkpoint.LastError != nil || checkpoint.NextPosition != 2 {
		t.Fatalf("a cut read was recorded: %#v", checkpoint)
	}
}

// Once the run's deadline has passed its context reports only that, so the task's shutdown must reach the read.
func TestAShutdownAfterTheRunsDeadlineStopsAReadInsideTheLease(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	hash2 := testHash(2)
	fixture.source.setHeads(2, hash2)
	fixture.source.setBlock(emptyBlock(2, hash2, testHash(1)))
	slowRead(fixture, 2, time.Hour)
	config := fixture.config
	config.ReadWithinLease, config.LeaseDuration, config.CleanupTimeout = true, 3*time.Second, 100*time.Millisecond
	scanner, err := NewScanner[testObservation](fixture.db, fixture.source, fixture.decoder, fixture.writer, config)
	if err != nil {
		t.Fatal(err)
	}

	shutdown, stop := context.WithCancel(context.Background())
	defer stop()
	run, cancel := tasks.RunContext(shutdown, 100*time.Millisecond)
	defer cancel()
	go func() { time.Sleep(300 * time.Millisecond); stop() }()
	started := time.Now()
	_, err = scanner.RunOnce(run)
	if took := time.Since(started); err == nil || took > time.Second {
		t.Fatalf("a shutdown 200 ms after the run's deadline = %v after %s; want the read stopped then, not at "+
			"the lease's 2.9 s", err, took)
	}
}
