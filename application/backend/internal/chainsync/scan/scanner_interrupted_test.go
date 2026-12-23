package scan

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

func TestAStepCutByItsContextReleasesTheLeaseWithoutAFailure(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	hash2 := testHash(2)
	fixture.source.setHeads(2, hash2)
	fixture.source.setBlock(emptyBlock(2, hash2, testHash(1)))
	if _, err := fixture.scanner.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	before := fixture.checkpoint(t)
	if before.ScannerStale || before.LastError != nil || before.NextPosition != 3 {
		t.Fatalf("checkpoint after a committed block = %#v", before)
	}

	fixture.source.setHeads(3, testHash(3))
	fixture.source.headsHook = func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	_, err := fixture.scanner.RunOnce(ctx)
	if !errors.Is(err, ErrStepInterrupted) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("interrupted step error = %v", err)
	}
	after := fixture.checkpoint(t)
	if after.LeaseOwner != nil || after.LeaseAcquiredAt != nil || after.LeaseExpiresAt != nil {
		t.Fatalf("interrupted step kept the lease: %#v", after)
	}
	if after.ScannerStale || after.LastError != nil || after.NextPosition != before.NextPosition {
		t.Fatalf("interrupted step was recorded as a failure: %#v", after)
	}
}

func TestAReadThatFailsWithinBudgetIsStillAFailure(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	fixture.source.setHeads(2, testHash(2))
	fixture.source.headsHook = func(context.Context) error { return errors.New("node refused") }

	_, err := fixture.scanner.RunOnce(context.Background())
	if errors.Is(err, ErrStepInterrupted) || err == nil {
		t.Fatalf("refused head read error = %v", err)
	}
	checkpoint := fixture.checkpoint(t)
	if !checkpoint.ScannerStale || checkpoint.LastError == nil || *checkpoint.LastError != "read_heads_failed" || checkpoint.LeaseOwner != nil {
		t.Fatalf("refused head read checkpoint = %#v", checkpoint)
	}
}

// A block the node cannot serve wedges the stream while its chain grows: the checkpoint's head, its time and the lag
// follow the node, so neither the lag alert nor the console reads the moment the wedge began.
func TestAWedgedStepStoresTheHeadItReadAndTheLagBehindIt(t *testing.T) {
	fixture := newScannerFixture(t, 1, nil)
	committed := fixture.checkpoint(t)
	unserved := errors.New("no longer served")
	fixture.source.setBlockError(2, unserved)
	step := func(ctx context.Context, head uint64, hash string, want error) models.ChainSyncCheckpoint {
		t.Helper()
		fixture.source.setHeads(head, hash)
		if result, err := fixture.scanner.RunOnce(ctx); err == nil || want != nil && !errors.Is(err, want) {
			t.Fatalf("premise: the step at head %d = %+v, %v; want %v", head, result, err, want)
		}
		return fixture.checkpoint(t)
	}
	requireHead := func(what string, got models.ChainSyncCheckpoint, position int64, hash string, lag int64) {
		t.Helper()
		if *got.ObservedPosition != position || *got.ObservedHash != hash || got.ScannerLag == nil || *got.ScannerLag != lag ||
			got.NextPosition != committed.NextPosition || !got.LastSuccessfulScanAt.Equal(*committed.LastSuccessfulScanAt) {
			t.Fatalf("%s: head %d %s, lag %v, next %d, scanned %s; want head %d, lag %d and no block taken", what,
				*got.ObservedPosition, *got.ObservedHash, got.ScannerLag, got.NextPosition, got.LastSuccessfulScanAt,
				position, lag)
		}
	}

	first := step(context.Background(), 9, testHash(9), unserved)
	requireHead("the wedge's first step", first, 9, testHash(9), 8)
	if !first.ScannerStale || !first.NodeHeadsObservedAt.After(*committed.NodeHeadsObservedAt) {
		t.Fatalf("the wedge's first step: stale %t, heads at %s, want stale and a time after %s", first.ScannerStale,
			first.NodeHeadsObservedAt, committed.NodeHeadsObservedAt)
	}
	requireHead("a later step", step(context.Background(), 110_001, testHash(77), unserved), 110_001, testHash(77), 110_000)

	// A node behind the one that answered before, then one behind the checkpoint: the stored head stays, so the
	// next start still provisions.
	requireHead("a node behind the last one", step(context.Background(), 5, testHash(5), unserved), 110_001, testHash(77), 110_000)
	behind := step(context.Background(), 0, testHash(0), nil) // no sentinel: named by the checkpoint
	if behind.LastError == nil || *behind.LastError != "node_head_behind_checkpoint" {
		t.Fatalf("premise: a head below the checkpoint = %v", behind.LastError)
	}
	requireHead("a node below the checkpoint", behind, 110_001, testHash(77), 110_000)
	if _, err := ProvisionAll(context.Background(), fixture.scanner); err != nil {
		t.Fatalf("a restart over the wedge: %v", err)
	}

	// Cut by its own time, it keeps the last good step's health, and still says how far behind it is.
	testutil.MustExec(t, fixture.db, `UPDATE chain_sync_checkpoints SET scanner_stale = false, last_error = NULL`)
	ctx, cancel := context.WithCancel(context.Background())
	fixture.source.blockHook = func(ctx context.Context, _ uint64) error { cancel(); <-ctx.Done(); return ctx.Err() }
	cut := step(ctx, 110_005, testHash(78), ErrStepInterrupted)
	requireHead("a cut step", cut, 110_005, testHash(78), 110_004)
	if cut.ScannerStale || cut.LastError != nil {
		t.Fatalf("a cut step was recorded as a failure: %#v", cut)
	}
}

// The fence of a reorg clears the lag until the rewind lands: a step failing behind it stores the head alone.
func TestAFailedStepBehindAReorgFenceStoresTheHeadAndNoLag(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	fixture.source.setHeads(2, testHash(2))
	fixture.source.setBlock(emptyBlock(2, testHash(2), testHash(1)))
	if _, err := fixture.scanner.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	fixture.source.setHeads(3, testHash(93))
	fixture.source.setBlock(emptyBlock(3, testHash(93), testHash(92)))
	refused := errors.New("node refused")
	fixture.source.setBlockError(1, refused)
	if _, err := fixture.scanner.RunOnce(context.Background()); !errors.Is(err, refused) {
		t.Fatalf("premise: the ancestor's header read = %v, want %v", err, refused)
	}
	got := fixture.checkpoint(t)
	if got.LastError == nil || *got.LastError != "read_reorg_ancestor_failed" {
		t.Fatalf("premise: last error = %v", got.LastError)
	}
	if *got.ObservedPosition != 3 || *got.ObservedHash != testHash(93) || got.ScannerLag != nil {
		t.Fatalf("head %d %s, lag %v; want head 3 and the fence's empty lag", *got.ObservedPosition, *got.ObservedHash,
			got.ScannerLag)
	}
}

func TestABlocksMetadataIsPersistedWithIt(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	hash2 := testHash(2)
	fixture.source.setHeads(2, hash2)
	block := emptyBlock(2, hash2, testHash(1))
	block.Metadata = map[string]any{"block_height": uint64(7)}
	fixture.source.setBlock(block)
	if _, err := fixture.scanner.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	var height, stream string
	if err := fixture.db.Raw(
		`SELECT metadata->>'block_height', metadata->>'stream' FROM chain_blocks WHERE blockchain_id = ? AND position = 2`,
		fixture.blockchainID).Row().Scan(&height, &stream); err != nil {
		t.Fatal(err)
	}
	if height != "7" || stream != testStream {
		t.Fatalf("block 2 metadata: block_height=%q stream=%q, want 7 and %q", height, stream, testStream)
	}
}
