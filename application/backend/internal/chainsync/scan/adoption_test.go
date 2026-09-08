package scan

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm/clause"
)

// publishAndAdopt does what provisioning.AdmitCanonicalAsset does to the
// rows a scanner reads: a newer activated revision exists and the checkpoint
// has been moved onto it. The scanner in the fixture is still pinned to 1.
func publishAndAdopt(t *testing.T, f scannerFixture, revision int64) {
	t.Helper()
	now := time.Now().UTC()
	manifest := datatypes.JSON([]byte(fmt.Sprintf(
		`[{"asset_id":%q,"asset_key":"native","standard":"native","amount_model":"atomic_integer","decimals":18,"identity":{"kind":"native"}}]`,
		f.assetID.String())))
	row := models.AssetAllowlistRevision{
		BlockchainID: f.blockchainID, Revision: revision, Manifest: manifest, AssetCount: 1,
		ContentHash: fmt.Sprintf("sha256:%s:%d", f.assetID, revision), CreatedBy: "adoption-test",
		ActivatedAt: now, CreatedAt: now.Add(-time.Second),
	}
	if err := f.db.Omit(clause.Associations).Create(&row).Error; err != nil {
		t.Fatalf("publish revision %d: %v", revision, err)
	}
	moved := f.db.Exec(`
		UPDATE chain_sync_checkpoints SET allowlist_revision = ?
		 WHERE blockchain_id = ? AND stream = ?`, revision, f.blockchainID, testStream)
	if moved.Error != nil || moved.RowsAffected != 1 {
		t.Fatalf("adopt revision %d on the checkpoint: rows=%d err=%v", revision, moved.RowsAffected, moved.Error)
	}
}

// adoptedDecoder is what a reloader hands back: the fixture's decoder again,
// but a distinct value, so the test can tell a swap from a no-op.
type adoptedDecoder struct {
	inner    *nativeTestDecoder
	revision int64
}

func (d *adoptedDecoder) Decode(observation testObservation) (DecodedTransaction, error) {
	return d.inner.Decode(observation)
}

func TestDriftWithoutAReloaderIsStillFatal(t *testing.T) {
	f := newScannerFixture(t, 8, nil)
	publishAndAdopt(t, f, 2)

	_, err := f.scanner.RunOnce(context.Background())
	if !errors.Is(err, ErrAllowlistRevisionDrift) {
		t.Fatalf("RunOnce error = %v, want ErrAllowlistRevisionDrift", err)
	}
	if got := f.scanner.Revision(); got != 1 {
		t.Fatalf("revision = %d after a fatal drift, want 1", got)
	}
}

func TestScannerAdoptsTheCheckpointsRevisionInProcess(t *testing.T) {
	f := newScannerFixture(t, 8, nil)
	var asked []int64
	swapped := &adoptedDecoder{inner: f.decoder}
	f.scanner.SetReloader(func(_ context.Context, revision int64) (Decoder[testObservation], error) {
		asked = append(asked, revision)
		swapped.revision = revision
		return swapped, nil
	})

	// Nothing to adopt yet: the reloader must not be consulted.
	if _, err := f.scanner.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce before adoption: %v", err)
	}
	if len(asked) != 0 {
		t.Fatalf("reloader ran %d times with nothing to adopt", len(asked))
	}

	publishAndAdopt(t, f, 2)
	result, err := f.scanner.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("RunOnce across an adoption: %v", err)
	}
	if result.Outcome != OutcomeNoWork {
		t.Fatalf("outcome = %s, want the caught-up tick to proceed as no_work", result.Outcome)
	}
	if len(asked) != 1 || asked[0] != 2 {
		t.Fatalf("reloader asked for %v, want exactly [2]", asked)
	}
	if got := f.scanner.Revision(); got != 2 {
		t.Fatalf("revision = %d after adoption, want 2", got)
	}
	if f.scanner.currentDecoder() != Decoder[testObservation](swapped) {
		t.Fatal("the scanner still decodes with the pre-adoption decoder")
	}

	// Settled: the next tick claims at revision 2 and reloads nothing.
	if _, err := f.scanner.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce after adoption: %v", err)
	}
	if len(asked) != 1 {
		t.Fatalf("reloader ran again with nothing new to adopt: %v", asked)
	}
	checkpoint := f.checkpoint(t)
	if checkpoint.LeaseOwner != nil {
		t.Fatalf("lease still held after the tick: owner %q", *checkpoint.LeaseOwner)
	}
}

func TestAFailedReloadKeepsTheOldRevisionAndStaysLoud(t *testing.T) {
	f := newScannerFixture(t, 8, nil)
	fail := true
	swapped := &adoptedDecoder{inner: f.decoder}
	f.scanner.SetReloader(func(_ context.Context, revision int64) (Decoder[testObservation], error) {
		if fail {
			return nil, errors.New("manifest names an asset this binding cannot key")
		}
		swapped.revision = revision
		return swapped, nil
	})
	publishAndAdopt(t, f, 2)

	_, err := f.scanner.RunOnce(context.Background())
	if !errors.Is(err, ErrAllowlistRevisionDrift) {
		t.Fatalf("RunOnce with a failing reloader = %v, want ErrAllowlistRevisionDrift", err)
	}
	if got := f.scanner.Revision(); got != 1 {
		t.Fatalf("revision = %d after a failed reload, want 1 (nothing half-adopted)", got)
	}
	if f.scanner.currentDecoder() == Decoder[testObservation](swapped) {
		t.Fatal("a failed reload swapped the decoder anyway")
	}

	// The next tick recovers once the reload can succeed.
	fail = false
	if _, err := f.scanner.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce after the reload recovered: %v", err)
	}
	if got := f.scanner.Revision(); got != 2 {
		t.Fatalf("revision = %d after recovery, want 2", got)
	}
}

func TestACheckpointBehindTheScannerIsNeverFollowed(t *testing.T) {
	f := newScannerFixture(t, 8, nil)
	f.scanner.SetReloader(func(context.Context, int64) (Decoder[testObservation], error) {
		t.Fatal("reloader ran for a checkpoint behind the scanner")
		return nil, nil
	})
	// A checkpoint at a LOWER revision than the scanner: only a provisioning
	// fault produces it, and following it would decode with a token map the
	// checkpoint never adopted.
	publishAndAdopt(t, f, 2)
	f.scanner.mu.Lock()
	f.scanner.revision = 3
	f.scanner.mu.Unlock()

	_, err := f.scanner.RunOnce(context.Background())
	if !errors.Is(err, ErrAllowlistRevisionDrift) {
		t.Fatalf("RunOnce = %v, want ErrAllowlistRevisionDrift", err)
	}
}

func TestAdoptedRevisionIsStampedOnTheNextCommittedBlock(t *testing.T) {
	f := newScannerFixture(t, 8, nil)
	f.scanner.SetReloader(func(_ context.Context, revision int64) (Decoder[testObservation], error) {
		return &adoptedDecoder{inner: f.decoder, revision: revision}, nil
	})
	publishAndAdopt(t, f, 2)

	// Block 2 arrives after the adoption; its canonical batch must carry the
	// revision the scanner now decodes with, or the spend gate that joins
	// events to the checkpoint's revision would refuse every effect in it.
	// A transfer, not an empty block: the stamp lives on chain_events, and an
	// empty block writes none.
	hash2 := testHash(2)
	f.source.setBlock(transferBlock(2, hash2, testHash(1), testHash(902)))
	f.source.setHeads(2, hash2)

	result, err := f.scanner.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("RunOnce committing a block after adoption: %v", err)
	}
	if result.Outcome != OutcomeBlock {
		t.Fatalf("outcome = %s, want block_committed", result.Outcome)
	}
	var stamped []int64
	if err := f.db.Model(&models.ChainEvent{}).
		Where("blockchain_id = ?", f.blockchainID).
		Pluck("allowlist_revision", &stamped).Error; err != nil {
		t.Fatalf("read the committed events: %v", err)
	}
	if len(stamped) == 0 {
		t.Fatal("the transfer block committed no events, so the stamp was never exercised")
	}
	for _, revision := range stamped {
		if revision != 2 {
			t.Fatalf("an event carries revision %d, want the adopted 2 (all: %v)", revision, stamped)
		}
	}
	_ = uuid.Nil
}
