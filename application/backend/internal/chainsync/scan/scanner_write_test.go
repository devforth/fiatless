package scan

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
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

// A recovery compares when a block was stored with its opening, both on the database's clock: the application's clock,
// here a day ahead, stamps nothing.
func TestTheDatabaseClockStampsWhenABlockWasStored(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	ahead := fixture.db.Session(&gorm.Session{NowFunc: func() time.Time { return time.Now().Add(24 * time.Hour) }})
	var stored bool
	if err := ahead.Transaction(func(tx *gorm.DB) error {
		block, err := ensureCanonicalBlock(tx, fixture.blockchainID, testStream, BlockHeader{
			Position: 50, Hash: testHash(50), ParentHash: testHash(49), BlockTime: time.Now()}, false)
		if err != nil {
			return err
		}
		return tx.Raw(`SELECT created_at BETWEEN clock_timestamp() - interval '1 minute' AND clock_timestamp()
			AND updated_at = created_at FROM chain_blocks WHERE id = ?`, block.ID).Scan(&stored).Error
	}); err != nil {
		t.Fatal(err)
	}
	if !stored {
		t.Fatal("a block was stamped stored by the application's clock, a day ahead of the database's")
	}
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

// Waits delay at its first call only, as a database slow to take back one block's postings.
type onceSlowProjector struct {
	delay time.Duration
	slept atomic.Bool
}

func (p *onceSlowProjector) ReverseReorgTx(ctx context.Context, _ *gorm.DB, _ uuid.UUID, _ time.Time) error {
	if p.slept.Swap(true) {
		return nil
	}
	select {
	case <-time.After(p.delay):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// A block of more rows than the configured lease writes in, on any network, gets a lease its rows take,
// and so does the rewind that takes it back; with the configured lease alone both are cut every run.
func TestADenseBlocksWriteAndRewindGetALeaseSizedByTheirRows(t *testing.T) {
	testutil.Budget(t)
	fixture := newScannerFixture(t, 8, nil)
	dense := transferBlock(2, testHash(2), testHash(1), testHash(300000))
	for index := 1; index < 2000; index++ {
		observation := dense.Observations[0]
		observation.TxHash, observation.TransactionIndex = testHash(300000+index), uint64(index)
		dense.Observations = append(dense.Observations, observation)
	}
	fixture.source.setBlock(dense)
	fixture.source.setHeads(2, testHash(2))
	config := fixture.config
	config.Owner, config.LeaseDuration, config.CleanupTimeout = "dense-writer", 2*time.Second, 500*time.Millisecond
	scanner, err := NewScanner(fixture.db, fixture.source, fixture.decoder,
		slowWriter{base: fixture.writer, delay: 3 * time.Second}, config)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if result, err := scanner.RunOnce(ctx); err != nil || result.Outcome != OutcomeBlock || result.NextPosition != 3 {
		t.Fatalf("a block of 2,000 transfers written in 3s past a 2s lease: %+v, %v; want it committed", result, err)
	}

	fixture.source.setBlock(emptyBlock(2, testHash(902), testHash(1)))
	fixture.source.setBlock(emptyBlock(3, testHash(903), testHash(902)))
	fixture.source.setHeads(3, testHash(903))
	config.Owner, config.ReorgProjector = "dense-rewinder", &onceSlowProjector{delay: 2500 * time.Millisecond}
	rewinder, err := NewScanner(fixture.db, fixture.source, fixture.decoder, fixture.writer, config)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel = context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if result, err := rewinder.RunOnce(ctx); err != nil || result.Outcome != OutcomeRewound {
		t.Fatalf("the rewind of 4,000 events taking 2.5s past a 2s lease: %+v, %v; want it rewound", result, err)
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
