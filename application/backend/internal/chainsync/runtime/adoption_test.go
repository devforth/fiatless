package runtime_test

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	chainruntime "fiatless/internal/chainsync/runtime"
	"fiatless/internal/chainsync/scan"
	"fiatless/internal/historybackfill"
	"fiatless/internal/models"
	"fiatless/internal/tasks"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// A token admitted from the console publishes a new allowlist revision and the
// running scanner adopts it without a restart. The decoder swap is proven in
// chainsync/scan; this is the other half, and the one a wallet's backfill
// depends on: the bundle must also replace the HISTORY lane it composed at
// startup, because that lane holds a decoder of its own. A backfill still
// holding the startup decoder reads the new token's transfers as a stranger's
// and marks the wallet 'completed' having imported none of them — and nothing
// re-runs a completed wallet.

func TestMain(m *testing.M) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		fmt.Fprintln(os.Stderr, "start shared postgres:", err)
		os.Exit(1)
	}
	code := m.Run()
	cleanup()
	os.Exit(code)
}

const (
	stubStream    = "live:stub:canonical:v1"
	stubProvider  = "stub-node"
	stubNamespace = "stub"
	stubReference = "0xadopt"
)

type stubObservation struct{}

// stubDecoder decodes nothing: this test is about which lane the bundle holds,
// not what it imports.
type stubDecoder struct{}

func (stubDecoder) Decode(stubObservation) (scan.DecodedTransaction, error) {
	return scan.DecodedTransaction{}, nil
}

type stubAdapter struct{ key historybackfill.AdapterKey }

func (a stubAdapter) Key() historybackfill.AdapterKey { return a.key }

func (stubAdapter) FetchPage(
	context.Context, historybackfill.Job,
) (historybackfill.Page, error) {
	return historybackfill.Page{}, nil
}

// stubSource holds one block, so every tick after provisioning is caught-up
// work: the claim is what adopts, and nothing else has to succeed for this
// test to mean what it says.
type stubSource struct {
	heads  scan.Heads
	header scan.BlockHeader
	block  scan.BlockEnvelope[stubObservation]
}

func (s *stubSource) Heads(context.Context) (scan.Heads, error) { return s.heads, nil }

func (s *stubSource) Header(_ context.Context, position uint64) (scan.BlockHeader, error) {
	if position != s.block.Position {
		return scan.BlockHeader{}, fmt.Errorf("missing stub header %d", position)
	}
	return s.header, nil
}

func (s *stubSource) Block(
	_ context.Context, position uint64,
) (scan.BlockEnvelope[stubObservation], error) {
	if position != s.block.Position {
		return scan.BlockEnvelope[stubObservation]{},
			fmt.Errorf("missing stub block %d", position)
	}
	return s.block, nil
}

// newestActivatedRevision is what a chain's real loader reads to pin itself.
func newestActivatedRevision(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) int64 {
	t.Helper()
	var revision int64
	if err := db.Raw(`
		SELECT COALESCE(max(revision), 0) FROM asset_allowlist_revisions
		 WHERE blockchain_id = ? AND activated_at <= CURRENT_TIMESTAMP
	`, blockchainID).Scan(&revision).Error; err != nil {
		t.Fatalf("read the newest activated revision: %v", err)
	}
	return revision
}

// publishAndAdopt does to the rows what provisioning.AdmitCanonicalAsset does:
// a newer activated revision exists and every checkpoint has been moved onto
// it, in one transaction. The manifest is revision 1's, because what this test
// varies is the revision number the loader sees, not its contents.
func publishAndAdopt(t *testing.T, db *gorm.DB, blockchainID uuid.UUID, revision int64) {
	t.Helper()
	var head struct {
		Manifest   datatypes.JSON `gorm:"column:manifest"`
		AssetCount int            `gorm:"column:asset_count"`
	}
	if err := db.Raw(`
		SELECT manifest, asset_count FROM asset_allowlist_revisions
		 WHERE blockchain_id = ? ORDER BY revision DESC LIMIT 1
	`, blockchainID).Scan(&head).Error; err != nil {
		t.Fatalf("read the live manifest: %v", err)
	}
	now := time.Now().UTC()
	if err := db.Omit(clause.Associations).Create(&models.AssetAllowlistRevision{
		BlockchainID: blockchainID, Revision: revision,
		Manifest: head.Manifest, AssetCount: head.AssetCount,
		ContentHash: fmt.Sprintf("sha256:adoption:%d", revision),
		CreatedBy:   "adoption-test", ActivatedAt: now, CreatedAt: now.Add(-time.Second),
	}).Error; err != nil {
		t.Fatalf("publish revision %d: %v", revision, err)
	}
	moved := db.Exec(`
		UPDATE chain_sync_checkpoints SET allowlist_revision = ?
		 WHERE blockchain_id = ?`, revision, blockchainID)
	if moved.Error != nil || moved.RowsAffected == 0 {
		t.Fatalf("adopt revision %d: rows=%d err=%v", revision, moved.RowsAffected, moved.Error)
	}
}

func TestAdoptingARevisionRebuildsTheHistoryLane(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	for _, row := range []any{
		&models.Coin{
			ID: coinID, Code: "stub-" + coinID.String(), Name: "Stub", Symbol: "STUB", IsActive: true,
		},
		&models.Chain{
			ID: chainID, Code: "stub-" + chainID.String(), Name: "Stub", Symbol: "STUB",
			NativeCoinID: &coinID, IsActive: true,
		},
		&models.Blockchain{
			ID: blockchainID, ChainID: chainID, Name: "Stub adoption test", Symbol: "STUB",
			Network: models.BlockchainNetwork(models.TronTestnetNile),
		},
	} {
		if err := db.Omit(clause.Associations).Create(row).Error; err != nil {
			t.Fatalf("seed the stub network %T: %v", row, err)
		}
	}

	anchor := scan.Head{Position: 1, Hash: fmt.Sprintf("0x%064x", 1)}
	source := &stubSource{
		heads: scan.Heads{
			Observed: anchor, Safe: &anchor, Finalized: &anchor, ObservedAt: time.Now().UTC(),
		},
		block: scan.BlockEnvelope[stubObservation]{
			Position: 1, Hash: anchor.Hash, ParentHash: fmt.Sprintf("0x%064x", 0),
			BlockTime: time.Now().UTC().Add(-time.Minute),
		},
	}
	source.header = source.block.Header()

	// Every call composes a NEW history lane, exactly as a chain's loader does:
	// the lane carries the decoder loaded beside it, so the two can never
	// disagree about which tokens exist.
	var loads int
	loadAssets := func(context.Context) (chainruntime.Assets[stubObservation], error) {
		loads++
		history, err := chainruntime.ComposeHistory(
			db, "Stub", blockchainID, chainruntime.HistoryLane{
				Adapter: stubAdapter{key: historybackfill.AdapterKey{
					BlockchainID: blockchainID, Provider: stubProvider, Stream: stubStream,
				}},
				Plan: historybackfill.ActivationPlan{
					BlockchainID: blockchainID, CheckpointStream: stubStream,
					CheckpointMaxAge: time.Hour, MaxAttempts: 3,
					Streams: []historybackfill.StreamPlan{{
						Provider: stubProvider, Stream: stubStream,
						AssetStandards: []models.AssetStandard{models.AssetStandardNative},
					}},
				},
				Config: historybackfill.DefaultConfig(),
			})
		if err != nil {
			return chainruntime.Assets[stubObservation]{}, err
		}
		return chainruntime.Assets[stubObservation]{
			Revision: newestActivatedRevision(t, db, blockchainID),
			Decoder:  stubDecoder{}, History: history,
		}, nil
	}

	bundle, err := chainruntime.New(db, chainruntime.Spec[stubObservation]{
		Name: "stub", Label: "Stub", Namespace: stubNamespace,
		References: []string{stubReference}, NativeDecimals: 6,
		Stream: stubStream, Provider: stubProvider, Source: source,
		VerifyIdentity: func(context.Context) error { return nil },
		LoadAssets:     loadAssets,
	}, chainruntime.Network{
		BlockchainID: blockchainID, Reference: stubReference,
	}, chainruntime.Config{
		Owner: "stub-adoption", RequiredConfirmations: 1, MaxReorgDepth: 8,
		ScannerPollInterval: time.Second, ScannerDrainTimeout: time.Minute,
		ScannerLeaseDuration: time.Minute, ScannerStaleAfter: 5 * time.Minute,
		LiveDrainMaxSteps:        4,
		ConfirmationPollInterval: time.Second, ConfirmationTimeout: time.Minute,
		ConfirmationDrainMaxTransactions: 10,
		WatchdogPollInterval:             time.Minute, WatchdogTimeout: time.Minute,
	})
	if err != nil {
		t.Fatalf("compose the stub runtime: %v", err)
	}
	if err := bundle.Provision(t.Context()); err != nil {
		t.Fatalf("provision the stub runtime: %v", err)
	}
	if loads != 1 {
		t.Fatalf("Provision ran the loader %d times, want once", loads)
	}
	composed := bundle.ActivationHook()
	if composed == nil {
		t.Fatal("the provisioned bundle contributes no activation hook, so this test " +
			"could not tell a replaced history lane from an absent one")
	}
	if bundle.Revision() != 1 {
		t.Fatalf("the provisioned bundle decodes revision %d, want 1", bundle.Revision())
	}

	// The admission: a superseding revision, adopted by the checkpoint, exactly
	// as the console's admit route publishes one while this process runs.
	publishAndAdopt(t, db, blockchainID, 2)

	live := liveTask(t, bundle)
	if err := live.Do(t.Context()); err != nil {
		t.Fatalf("the tick that should have adopted revision 2 failed: %v", err)
	}

	if bundle.Revision() != 2 {
		t.Fatalf("the scanner still decodes revision %d after the checkpoint adopted 2",
			bundle.Revision())
	}
	if loads != 2 {
		t.Fatalf("the loader ran %d times; the adopted revision was not loaded", loads)
	}
	adopted := bundle.ActivationHook()
	if adopted == nil {
		t.Fatal("the bundle dropped its history lane while adopting")
	}
	if adopted == composed {
		t.Fatal("the bundle kept the history lane it composed at startup: a wallet " +
			"backfilled after this admission would decode the new token's transfers " +
			"with the old token map and be marked 'completed' having imported none")
	}
	if timeout := bundle.HistoryTask().Timeout; timeout <= 0 {
		t.Fatalf("the rebuilt history lane schedules a task with timeout %s", timeout)
	}
}

// liveTask is the scanner loop the scheduler runs, taken from the published
// schedule rather than a private field: what adopts in production is what this
// test drives.
func liveTask(t *testing.T, bundle *chainruntime.Bundle[stubObservation]) tasks.Task {
	t.Helper()
	var scheduled []string
	for _, task := range bundle.Tasks() {
		scheduled = append(scheduled, task.Name)
		if strings.Contains(task.Name, "-live-") {
			return task
		}
	}
	t.Fatalf("the bundle publishes no live scanner task; its schedule is %v", scheduled)
	return tasks.Task{}
}
