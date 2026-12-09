package scan

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

// Takes back a transaction's postings as slowly as a database does thousands of them, or gives up with its context;
// then fails with refused, when set.
type slowProjector struct {
	delay   time.Duration
	refused error
}

func (p slowProjector) ReverseReorgTx(ctx context.Context, _ *gorm.DB, _ uuid.UUID, _ time.Time) error {
	select {
	case <-time.After(p.delay):
		return p.refused
	case <-ctx.Done():
		return ctx.Err()
	}
}

// A block whose transaction a reorg takes back, and the run that finds the reorg.
func reorgedFixture(t *testing.T, projector ReorgProjector) scannerFixture {
	t.Helper()
	return reorgedFixtureOf(t, projector, 1)
}

// The same with a block of transfers transactions, each a native transfer and its fee: two events and three effects.
func reorgedFixtureOf(t *testing.T, projector ReorgProjector, transfers int) scannerFixture {
	t.Helper()
	fixture := newScannerFixture(t, 8, projector)
	oldHash := testHash(811)
	block := transferBlock(2, oldHash, testHash(1), testHash(812))
	for index := 1; index < transfers; index++ {
		observation := block.Observations[0]
		observation.TxHash, observation.TransactionIndex = testHash(900000+index), uint64(index)
		block.Observations = append(block.Observations, observation)
	}
	fixture.source.setBlock(block)
	fixture.source.setHeads(2, oldHash)
	if _, err := fixture.scanner.RunOnce(t.Context()); err != nil {
		t.Fatalf("ingest the transaction: %v", err)
	}
	newHash2, hash3 := testHash(813), testHash(814)
	fixture.source.setBlock(emptyBlock(1, testHash(1), testHash(0)))
	fixture.source.setBlock(emptyBlock(2, newHash2, testHash(1)))
	fixture.source.setBlock(emptyBlock(3, hash3, newHash2))
	fixture.source.setHeads(3, hash3)
	return fixture
}

// Taking back a large posted payment may outlast the run, as a block's write may: inside its lease it commits, and
// past the lease, or at a shutdown, it is cut and rewound again by the next run, never a halt.
func TestARewindSlowerThanItsRunCommitsAndOnePastItsLeaseIsRetried(t *testing.T) {
	fixture := reorgedFixture(t, slowProjector{delay: 2 * time.Second})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	result, err := fixture.scanner.RunOnce(ctx)
	if err != nil || result.Outcome != OutcomeRewound {
		t.Fatalf("a rewind slower than its run: %+v, %v; want it rewound inside its lease", result, err)
	}

	// Refused after the run ended, inside its lease, it is a failure the checkpoint records, not a cut.
	lost := &pgconn.PgError{Code: "40P01", Message: "deadlock detected"}
	fixture = reorgedFixture(t, slowProjector{delay: 2 * time.Second, refused: lost})
	ctx, cancel = context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err = fixture.scanner.RunOnce(ctx)
	if checkpoint := fixture.checkpoint(t); !errors.Is(err, lost) || errors.Is(err, ErrStepInterrupted) ||
		checkpoint.HaltedAt != nil || checkpoint.LastError == nil || *checkpoint.LastError != "reorg_rewind_failed" {
		t.Fatalf("a rewind refused after its run: %v, checkpoint %#v; want it recorded, not halted", err, checkpoint)
	}

	for _, stop := range []string{"lease", "shutdown"} {
		fixture := reorgedFixture(t, nil)
		config := fixture.config
		config.Owner, config.LeaseDuration, config.CleanupTimeout = "slow-rewind-"+stop, 6*time.Second, 2*time.Second
		config.ReorgProjector = slowProjector{delay: time.Hour}
		scanner, err := NewScanner(fixture.db, fixture.source, fixture.decoder, fixture.writer, config)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		if stop == "shutdown" {
			time.AfterFunc(time.Second, cancel)
		}
		_, err = scanner.RunOnce(ctx)
		cancel()
		if !errors.Is(err, ErrStepInterrupted) || errors.Is(err, ErrHalted) ||
			errors.Is(err, ErrWriteInterrupted) != (stop == "lease") {
			t.Fatalf("a rewind cut by its %s: %v; want it interrupted, named a slow write only past its lease", stop, err)
		}
		checkpoint := fixture.checkpoint(t)
		if checkpoint.HaltedAt != nil || checkpoint.NextPosition != 3 || checkpoint.LeaseOwner != nil {
			t.Fatalf("checkpoint after a rewind cut by its %s = %#v, want it whole and free", stop, checkpoint)
		}
		config.ReorgProjector = slowProjector{}
		retried, err := NewScanner(fixture.db, fixture.source, fixture.decoder, fixture.writer, config)
		if err != nil {
			t.Fatal(err)
		}
		if result, err := retried.RunOnce(t.Context()); err != nil || result.Outcome != OutcomeRewound {
			t.Fatalf("the run after a rewind cut by its %s: %+v, %v; want it rewound", stop, result, err)
		}
	}
}

// Reads, at its first call in each run, the lease the rewind's run renewed (from its claim), then waits delay a call.
type leaseReadingProjector struct {
	delay   time.Duration
	read    bool
	renewed []time.Duration
}

func (p *leaseReadingProjector) ReverseReorgTx(ctx context.Context, tx *gorm.DB, _ uuid.UUID, _ time.Time) error {
	if !p.read {
		p.read = true
		renewed, err := renewedLease(tx)
		if err != nil {
			return err
		}
		p.renewed = append(p.renewed, renewed)
	}
	select {
	case <-time.After(p.delay):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// The lease the step holding the checkpoint renewed, from its claim; writes and rewinds read it under their lock.
func renewedLease(tx *gorm.DB) (time.Duration, error) {
	var micros int64
	err := tx.Raw(`SELECT (extract(epoch FROM lease_expires_at - lease_acquired_at) * 1000000)::bigint
		FROM chain_sync_checkpoints WHERE stream = ? AND lease_owner IS NOT NULL`, testStream).Row().Scan(&micros)
	return time.Duration(micros) * time.Microsecond, err
}

// R29-SCALE-REWIND-LEASE: a rewind runs 7 to 12 statements a transaction it takes back, so its lease counts them, beside
// the events it orphans and their effects; counted by events alone it was cut on every run at 2,000 transfers on a
// database half a millisecond away.
func TestARewindIsLeasedByTheTransactionsItTakesBackAndTheRowsItOrphans(t *testing.T) {
	testutil.Budget(t)
	fixture := reorgedFixtureOf(t, nil, 300)
	config := fixture.config
	config.Owner, config.LeaseDuration, config.CleanupTimeout = "counted-rewind", 2*time.Second, 500*time.Millisecond
	projector := &leaseReadingProjector{delay: 8 * time.Millisecond}
	config.ReorgProjector = projector
	scanner, err := NewScanner(fixture.db, fixture.source, fixture.decoder, fixture.writer, config)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	result, err := scanner.RunOnce(ctx)
	if err != nil || result.Outcome != OutcomeRewound {
		t.Fatalf("a rewind of 300 transactions at 8 ms each past a 2s lease: %+v, %v; want it rewound", result, err)
	}
	// 0.5 s to hand it back, 600 events and 900 effects at 1 ms, 300 transactions at 15 ms; plus the claim's own steps.
	if want := 6500 * time.Millisecond; len(projector.renewed) != 1 || projector.renewed[0] < want ||
		projector.renewed[0] > want+2*time.Second {
		t.Fatalf("the rewind's lease = %v, want %s from its claim", projector.renewed, want)
	}
}

// Whatever makes a rewind slower than its count (a database farther away, CPU, locks), each one its lease cuts gives
// the next twice the lease, so the network passes the reorg; a step that commits starts again from the sized lease.
func TestARewindItsLeaseCutIsRetriedUnderTwiceTheLease(t *testing.T) {
	testutil.Budget(t)
	fixture := reorgedFixtureOf(t, nil, 50)
	config := fixture.config
	config.Owner, config.LeaseDuration, config.CleanupTimeout = "growing-rewind", time.Second, 250*time.Millisecond
	// 50 transactions at 60 ms: 3 s, where 0.25 s, 250 rows and 50 transactions lease 1.25 s.
	projector := &leaseReadingProjector{delay: 60 * time.Millisecond}
	config.ReorgProjector = projector
	scanner, err := NewScanner(fixture.db, fixture.source, fixture.decoder, fixture.writer, config)
	if err != nil {
		t.Fatal(err)
	}
	sized := 1250 * time.Millisecond
	for run := 1; ; run++ {
		projector.read = false
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		result, err := scanner.RunOnce(ctx)
		cancel()
		if err == nil && result.Outcome == OutcomeRewound {
			break
		}
		next := sized << run
		if !errors.Is(err, ErrWriteInterrupted) || errors.Is(err, ErrHalted) ||
			!strings.Contains(err.Error(), "rewinds again under a "+next.String()+" lease") || run == 6 {
			t.Fatalf("run %d of a rewind slower than its lease: %+v, %v; want it cut, naming the %s lease next, "+
				"and rewound within 6 runs", run, result, err, next)
		}
	}
	if len(projector.renewed) < 2 {
		t.Fatalf("leases %v: want the 1.25s lease cut at least once", projector.renewed)
	}
	for run, renewed := range projector.renewed {
		if want := sized << run; renewed < want || renewed > want+2*time.Second {
			t.Fatalf("run %d's lease = %s (all %v), want %s: doubled for each cut before it", run+1, renewed,
				projector.renewed, want)
		}
	}

	// The next block's write gets its own sized lease, the configured second.
	var written []time.Duration
	scanner.writer = leaseReadingWriter{base: fixture.writer, renewed: &written}
	if result, err := scanner.RunOnce(context.Background()); err != nil || result.Outcome != OutcomeBlock {
		t.Fatalf("the block after the rewind: %+v, %v", result, err)
	}
	if len(written) != 1 || written[0] < time.Second || written[0] > 3*time.Second {
		t.Fatalf("the write after the rewind committed was leased %v, want the configured 1s again", written)
	}
}

// A reorg of more than 65,535 transactions failed its rewind on every run, as the revert bound one parameter per
// transaction and the database refuses a statement past that; no statement of a rewind binds per transaction now.
func TestARewindBindsNoParameterPerTransaction(t *testing.T) {
	fixture := reorgedFixtureOf(t, nil, 300)
	var most atomic.Int64
	count := func(db *gorm.DB) {
		for bound := int64(len(db.Statement.Vars)); ; {
			seen := most.Load()
			if bound <= seen || most.CompareAndSwap(seen, bound) {
				return
			}
		}
	}
	callbacks := fixture.db.Callback()
	for _, err := range []error{
		callbacks.Query().After("gorm:query").Register("test:bound_parameters", count),
		callbacks.Update().After("gorm:update").Register("test:bound_parameters", count),
		callbacks.Row().After("gorm:row").Register("test:bound_parameters", count),
		callbacks.Raw().After("gorm:raw").Register("test:bound_parameters", count),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	if result, err := fixture.scanner.RunOnce(t.Context()); err != nil || result.Outcome != OutcomeRewound {
		t.Fatalf("the rewind of 300 transactions: %+v, %v", result, err)
	}
	if bound := most.Load(); bound == 0 || bound > 64 {
		t.Fatalf("a statement of the rewind bound %d parameters for 300 transactions, want a few whatever their number",
			bound)
	}
}

// Reads the lease the block's write renewed before writing it.
type leaseReadingWriter struct {
	base    Writer
	renewed *[]time.Duration
}

func (w leaseReadingWriter) WriteTx(ctx context.Context, tx *gorm.DB, batch canonical.Batch) (canonical.Result, error) {
	renewed, err := renewedLease(tx)
	if err != nil {
		return canonical.Result{}, err
	}
	*w.renewed = append(*w.renewed, renewed)
	return w.base.WriteTx(ctx, tx, batch)
}

func (w leaseReadingWriter) PersistConflict(ctx context.Context, conflict *canonical.ContentConflictError) error {
	return w.base.PersistConflict(ctx, conflict)
}
