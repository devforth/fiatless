package scan

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"fiatless/internal/chainsync/canonical"

	"gorm.io/gorm"
)

// Waits delay before writing, or gives up with its context, as a database slow to take the block does; then refuses
// the block with refused, when set.
type slowWriter struct {
	base    Writer
	delay   time.Duration
	refused error
}

func (w slowWriter) WriteTx(ctx context.Context, tx *gorm.DB, batch canonical.Batch) (canonical.Result, error) {
	select {
	case <-time.After(w.delay):
	case <-ctx.Done():
		return canonical.Result{}, ctx.Err()
	}
	if w.refused != nil {
		return canonical.Result{}, w.refused
	}
	return w.base.WriteTx(ctx, tx, batch)
}

func (w slowWriter) PersistConflict(ctx context.Context, conflict *canonical.ContentConflictError) error {
	return w.base.PersistConflict(ctx, conflict)
}

func TestABlockSlowerToWriteThanTheRunStillCommits(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	hash2 := testHash(2)
	fixture.source.setBlock(transferBlock(2, hash2, testHash(1), testHash(201)))
	fixture.source.setHeads(2, hash2)
	scanner := fixture.replacementScanner(t, "slow-writer", slowWriter{base: fixture.writer, delay: 2 * time.Second})

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	result, err := scanner.RunOnce(ctx)
	if err != nil || result.Outcome != OutcomeBlock || result.NextPosition != 3 {
		t.Fatalf("a block written past its run: result %+v, err %v", result, err)
	}
	checkpoint := fixture.checkpoint(t)
	if checkpoint.NextPosition != 3 || checkpoint.LeaseOwner != nil || checkpoint.ScannerStale || checkpoint.LastError != nil {
		t.Fatalf("checkpoint after a block written past its run = %#v", checkpoint)
	}
}

// A write refused after the run ended is a failure the checkpoint records, not a cut that leaves no trace.
func TestABlockWriteRefusedAfterTheRunIsRecorded(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	hash2 := testHash(2)
	fixture.source.setBlock(transferBlock(2, hash2, testHash(1), testHash(201)))
	fixture.source.setHeads(2, hash2)
	refused := errors.New("the database refused the block")
	scanner := fixture.replacementScanner(t, "refusing-writer",
		slowWriter{base: fixture.writer, delay: 2 * time.Second, refused: refused})

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err := scanner.RunOnce(ctx)
	if !errors.Is(err, refused) || errors.Is(err, ErrStepInterrupted) {
		t.Fatalf("a write refused after the run: %v", err)
	}
	checkpoint := fixture.checkpoint(t)
	if checkpoint.NextPosition != 2 || checkpoint.LeaseOwner != nil || !checkpoint.ScannerStale ||
		checkpoint.LastError == nil || *checkpoint.LastError != "commit_failed" {
		t.Fatalf("checkpoint after a write refused past the run = %#v", checkpoint)
	}
}

// A shutdown is not the run's deadline: it stops the write at once and hands the lease back, naming no slow write.
func TestABlockWriteStopsWhenTheProcessShutsDown(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	hash2 := testHash(2)
	fixture.source.setBlock(transferBlock(2, hash2, testHash(1), testHash(201)))
	fixture.source.setHeads(2, hash2)
	scanner := fixture.replacementScanner(t, "stopped-writer", slowWriter{base: fixture.writer, delay: time.Hour})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(time.Second, cancel)
	started := time.Now()
	_, err := scanner.RunOnce(ctx)
	if stopped := time.Since(started); !errors.Is(err, ErrStepInterrupted) || errors.Is(err, ErrWriteInterrupted) ||
		stopped > 5*time.Second {
		t.Fatalf("a write the shutdown stopped after %s: %v", stopped, err)
	}
	checkpoint := fixture.checkpoint(t)
	if checkpoint.NextPosition != 2 || checkpoint.LeaseOwner != nil || checkpoint.ScannerStale || checkpoint.LastError != nil {
		t.Fatalf("checkpoint after the shutdown stopped the write = %#v", checkpoint)
	}
}

// The read ends inside the run and most of the lease, so only the renewed lease, less the time kept to hand it
// back, bounds the write.
func TestABlockWriteThatOutlastsItsLeaseIsCutAndNamed(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	hash2 := testHash(2)
	fixture.source.setBlock(transferBlock(2, hash2, testHash(1), testHash(201)))
	fixture.source.setHeads(2, hash2)
	var read atomic.Int64
	fixture.source.blockHook = func(ctx context.Context, position uint64) error {
		select {
		case <-time.After(2500 * time.Millisecond):
			read.Store(time.Now().UnixNano())
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	config := fixture.config
	config.Owner, config.LeaseDuration, config.CleanupTimeout = "outlasting-writer", 6*time.Second, 2*time.Second
	scanner, err := NewScanner(fixture.db, fixture.source, fixture.decoder, slowWriter{base: fixture.writer, delay: time.Hour}, config)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	_, err = scanner.RunOnce(ctx)
	if !errors.Is(err, ErrWriteInterrupted) || !errors.Is(err, ErrStepInterrupted) || errors.Is(err, ErrLeaseLost) {
		t.Fatalf("a write that outlasted its lease: %v", err)
	}
	if written := time.Since(time.Unix(0, read.Load())); written < 3500*time.Millisecond || written > 5*time.Second {
		t.Fatalf("the write ran %s after the read, want the renewed 6s lease less the 2s kept to release it", written)
	}
	checkpoint := fixture.checkpoint(t)
	if checkpoint.NextPosition != 2 || checkpoint.LeaseOwner != nil || checkpoint.ScannerStale || checkpoint.LastError != nil {
		t.Fatalf("checkpoint after the write was cut = %#v", checkpoint)
	}
}
