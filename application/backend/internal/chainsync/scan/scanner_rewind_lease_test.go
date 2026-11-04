package scan

import (
	"context"
	"errors"
	"testing"
	"time"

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
	fixture := newScannerFixture(t, 8, projector)
	oldHash := testHash(811)
	fixture.source.setBlock(transferBlock(2, oldHash, testHash(1), testHash(812)))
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
