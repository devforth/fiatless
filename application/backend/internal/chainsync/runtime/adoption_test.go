package runtime_test

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	chainruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/runtime"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/tasks"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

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

// Reuses revision 1's manifest: only the revision number matters here.
func publishAndAdopt(t *testing.T, db *gorm.DB, blockchainID uuid.UUID, revision int64) {
	t.Helper()
	var head struct {
		Manifest datatypes.JSON `gorm:"column:manifest"`
	}
	if err := db.Raw(`
		SELECT manifest FROM asset_allowlist_revisions
		 WHERE blockchain_id = ? ORDER BY revision DESC LIMIT 1
	`, blockchainID).Scan(&head).Error; err != nil {
		t.Fatalf("read the live manifest: %v", err)
	}
	now := time.Now().UTC()
	if err := db.Omit(clause.Associations).Create(&models.AssetAllowlistRevision{
		BlockchainID: blockchainID, Revision: revision,
		Manifest:    head.Manifest,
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
			ID: coinID, Code: "stub-" + coinID.String(), Name: "Stub", Symbol: "STUB",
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

	// How often the runtime loaded its assets, and the revision it loaded last.
	var loads int
	var loaded int64
	loadAssets := func(context.Context) (chainruntime.Assets[stubObservation], error) {
		loads++
		history, err := chainruntime.ComposeHistory(
			db, "Stub", blockchainID, chainruntime.HistoryLane{
				Adapter: stubAdapter{key: historybackfill.AdapterKey{
					BlockchainID: blockchainID, Provider: stubProvider, Stream: stubStream,
				}},
				Plan: historybackfill.EnrollmentPlan{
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
		loaded = newestActivatedRevision(t, db, blockchainID)
		return chainruntime.Assets[stubObservation]{
			Revision: loaded, Decoder: stubDecoder{}, History: history,
		}, nil
	}

	bundle, err := chainruntime.New(db, chainruntime.Spec[stubObservation]{
		Name: "stub", Label: "Stub", Namespace: stubNamespace,
		References: []string{stubReference}, NativeDecimals: 6,
		Stream: stubStream, Provider: stubProvider, Source: scan.Envelopes[stubObservation](source),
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
	composed := bundle.HistoryLane()
	if composed == nil || !bundle.HasHistory() {
		t.Fatal("the provisioned bundle composes no history lane, so this test " +
			"could not tell a replaced history lane from an absent one")
	}
	if loaded != 1 {
		t.Fatalf("the provisioned bundle decodes revision %d, want 1", loaded)
	}

	publishAndAdopt(t, db, blockchainID, 2)

	live := liveTask(t, bundle)
	if err := live.Do(t.Context()); err != nil {
		t.Fatalf("the tick that should have adopted revision 2 failed: %v", err)
	}

	if loaded != 2 {
		t.Fatalf("the scanner still decodes revision %d after the checkpoint adopted 2", loaded)
	}
	if loads != 2 {
		t.Fatalf("the loader ran %d times; the adopted revision was not loaded", loads)
	}
	adopted := bundle.HistoryLane()
	if adopted == nil || !bundle.HasHistory() {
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
