package solana

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	chainsolana "github.com/devforth/fiatless/application/backend/internal/chainsync/solana"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// Overlap is routine: a resumed wallet freezes a new boundary over a range live already covered.
func TestLiveAndHistoryImportAnOverlapExactlyOnce(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID, assetID := seedSolanaNetwork(t, db)
	depositWalletID := seedDepositWallet(t, db, networkID, assetID)
	seedLiveCheckpoint(t, db, networkID)
	ctx := context.Background()

	observation := transferObservation(900, otherAddress, walletAddress, 0x55)
	decoder, err := chainsolana.NewDecoder(
		chainsolana.Asset{ChainAssetID: assetID, Decimals: 9}, nil)
	if err != nil {
		t.Fatalf("compose a decoder: %v", err)
	}
	decoded, err := decoder.Decode(observation)
	if err != nil {
		t.Fatalf("decode the observation: %v", err)
	}
	eventTime := time.Now().UTC().Add(-time.Hour)

	// Ownership links first: an effect written before them is dropped.
	enqueuer, err := historybackfill.NewEnrollmentEnqueuer(EnrollmentPlan(networkID, time.Minute, 5))
	if err != nil {
		t.Fatalf("compose the activation plan: %v", err)
	}
	testutil.SetCreationFloor(t, db, depositWalletID)
	if enrolled, err := enqueuer.EnqueueExistingWallets(ctx, db, []uuid.UUID{networkID}, 1); err != nil || enrolled.Processed != 1 {
		t.Fatalf("enroll the deposit wallet's history: %+v, %v", enrolled, err)
	}

	writer, err := canonical.NewWriter(
		db, canonical.WithAddressMode(networkID, canonical.AddressExact))
	if err != nil {
		t.Fatalf("compose the canonical writer: %v", err)
	}
	// Use the decoder's coordinates: a CHECK ties inclusion to the cited block's exact position and hash.
	shape, err := scan.CanonicalTransaction(
		decoded, nil, &eventTime, "solana-jsonrpc:block:"+observation.BlockHash)
	if err != nil {
		t.Fatalf("build the live transaction shape: %v", err)
	}
	blockID := seedCanonicalBlock(
		t, db, networkID, shape.Block.Position, shape.Block.Hash, eventTime)
	liveTransaction, err := scan.CanonicalTransaction(
		decoded, &blockID, &eventTime, "solana-jsonrpc:block:"+observation.BlockHash)
	if err != nil {
		t.Fatalf("build the live transaction: %v", err)
	}
	if _, err := writer.Write(ctx, canonical.Batch{
		BlockchainID: networkID, AllowlistRevision: 1,
		Source: models.ChainEventSourceNode, Provider: "solana-jsonrpc",
		Status: models.ChainEventStatusObserved, Finality: models.ChainFinalityProvisional,
		ObservedAt: time.Now().UTC(), Transactions: []canonical.Transaction{liveTransaction},
	}); err != nil {
		t.Fatalf("write the live batch: %v", err)
	}
	live := countCanonicalRows(t, db, networkID)
	if live.transactions != 1 || live.credited != 1.5 {
		t.Fatalf("the live write produced %+v; the fixture is not a real 1.5 SOL deposit", live)
	}

	discovery := &stubDiscovery{pages: map[string][]DiscoveryPage{
		walletAddress: {{Slots: []int64{900}, Exhausted: true}},
	}}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chainsolana.Observation]{
		900: {
			Position: 900, Hash: observation.BlockHash, BlockTime: eventTime,
			Observations: []chainsolana.Observation{observation},
		},
	}}
	worker := newConvergenceWorker(t, db, networkID, assetID, discovery, blocks)
	for cycle := 0; cycle < 4; cycle++ {
		if _, err := worker.RunOnce(ctx); err != nil {
			t.Fatalf("history cycle %d: %v", cycle, err)
		}
	}

	var deposit models.DepositWallet
	if err := db.First(&deposit, "id = ?", depositWalletID).Error; err != nil {
		t.Fatalf("read the deposit wallet: %v", err)
	}
	if deposit.HistorySyncStatus != models.DepositHistorySyncStatusCompleted {
		t.Fatalf("history_sync_status = %q, want completed", deposit.HistorySyncStatus)
	}
	after := countCanonicalRows(t, db, networkID)
	if after != live {
		t.Fatalf("re-importing the overlap changed the canonical rows: %+v -> %+v; "+
			"a second effect for one on-chain movement doubles the wallet's balance",
			live, after)
	}
}

func TestADuplicatePageDeliversTheSameRowsOnce(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID, assetID := seedSolanaNetwork(t, db)
	depositWalletID := seedDepositWallet(t, db, networkID, assetID)
	seedLiveCheckpoint(t, db, networkID)
	ctx := context.Background()

	enqueuer, err := historybackfill.NewEnrollmentEnqueuer(EnrollmentPlan(networkID, time.Minute, 5))
	if err != nil {
		t.Fatalf("compose the activation plan: %v", err)
	}
	testutil.SetCreationFloor(t, db, depositWalletID)
	if enrolled, err := enqueuer.EnqueueExistingWallets(ctx, db, []uuid.UUID{networkID}, 1); err != nil || enrolled.Processed != 1 {
		t.Fatalf("enroll the deposit wallet's history: %+v, %v", enrolled, err)
	}

	observation := transferObservation(900, otherAddress, walletAddress, 0x56)
	// The same slot on two consecutive pages is what a redelivered page looks like to the store.
	discovery := &stubDiscovery{pages: map[string][]DiscoveryPage{
		walletAddress: {
			{Slots: []int64{900}, Next: signature(0x61)},
			{Slots: []int64{900}, Exhausted: true},
		},
	}}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chainsolana.Observation]{
		900: {
			Position: 900, Hash: observation.BlockHash,
			BlockTime:    time.Now().UTC().Add(-time.Hour),
			Observations: []chainsolana.Observation{observation},
		},
	}}
	worker := newConvergenceWorker(t, db, networkID, assetID, discovery, blocks)
	for cycle := 0; cycle < 5; cycle++ {
		if _, err := worker.RunOnce(ctx); err != nil {
			t.Fatalf("history cycle %d: %v", cycle, err)
		}
	}

	counts := countCanonicalRows(t, db, networkID)
	if counts.transactions != 1 || counts.credited != 1.5 {
		t.Fatalf("a duplicated page produced %+v, want one transaction and exactly "+
			"1.5 credited; a second effect for one movement doubles the balance", counts)
	}
	var deposit models.DepositWallet
	if err := db.First(&deposit, "id = ?", depositWalletID).Error; err != nil {
		t.Fatalf("read the deposit wallet: %v", err)
	}
	if deposit.HistorySyncStatus != models.DepositHistorySyncStatusCompleted {
		t.Fatalf("history_sync_status = %q, want completed", deposit.HistorySyncStatus)
	}
}

type canonicalCounts struct {
	transactions, events, effects int64
	// credited catches what row counts miss: two well-formed effects for one movement.
	credited float64
}

func countCanonicalRows(t *testing.T, db *gorm.DB, networkID uuid.UUID) canonicalCounts {
	t.Helper()
	var counts canonicalCounts
	for query, target := range map[string]*int64{
		"SELECT COUNT(*) FROM chain_transactions WHERE blockchain_id = ?": &counts.transactions,
		"SELECT COUNT(*) FROM chain_events WHERE blockchain_id = ?":       &counts.events,
		"SELECT COUNT(*) FROM chain_effects WHERE blockchain_id = ?":      &counts.effects,
	} {
		if err := db.Raw(query, networkID).Scan(target).Error; err != nil {
			t.Fatalf("count canonical rows: %v", err)
		}
	}
	if err := db.Raw(`
		SELECT COALESCE(SUM(amount), 0)::float8
		FROM chain_effects WHERE blockchain_id = ? AND address = ?
	`, networkID, walletAddress).Scan(&counts.credited).Error; err != nil {
		t.Fatalf("sum the wallet credit: %v", err)
	}
	return counts
}

func newConvergenceWorker(
	t *testing.T, db *gorm.DB, networkID, assetID uuid.UUID,
	discovery Discovery, blocks BlockSource,
) *historybackfill.Worker {
	t.Helper()
	decoder, err := chainsolana.NewDecoder(
		chainsolana.Asset{ChainAssetID: assetID, Decimals: 9}, nil)
	if err != nil {
		t.Fatalf("compose a decoder: %v", err)
	}
	loader, err := NewSQLAssetLoader(db)
	if err != nil {
		t.Fatalf("compose the asset loader: %v", err)
	}
	adapter, err := NewAdapter(networkID, discovery, blocks, decoder, loader, Config{})
	if err != nil {
		t.Fatalf("compose the adapter: %v", err)
	}
	registry, err := historybackfill.NewRegistry(adapter)
	if err != nil {
		t.Fatalf("register the adapter: %v", err)
	}
	writer, err := canonical.NewWriter(
		db, canonical.WithAddressMode(networkID, canonical.AddressExact))
	if err != nil {
		t.Fatalf("compose the canonical writer: %v", err)
	}
	pageWriter, err := historybackfill.NewCanonicalPageWriter(writer)
	if err != nil {
		t.Fatalf("compose the page writer: %v", err)
	}
	store, err := historybackfill.NewSQLStore(db, pageWriter)
	if err != nil {
		t.Fatalf("compose the history store: %v", err)
	}
	worker, err := historybackfill.NewWorker(store, registry, historybackfill.DefaultConfig())
	if err != nil {
		t.Fatalf("compose the history worker: %v", err)
	}
	return worker
}

// A node batch must cite an authoritative block row; an indexer batch must not.
func seedCanonicalBlock(
	t *testing.T, db *gorm.DB, networkID uuid.UUID,
	position int64, hash string, blockTime time.Time,
) uuid.UUID {
	t.Helper()
	id := uuid.New()
	blockHash := hash
	when := blockTime
	if err := db.Omit(clause.Associations).Create(&models.ChainBlock{
		ID: id, BlockchainID: networkID, Position: position,
		BlockHash: &blockHash, BlockTime: &when,
		Status:     models.ChainBlockStatusCanonical,
		Metadata:   datatypes.JSON([]byte(`{}`)),
		ParentHash: new("fixture-parent"),
	}).Error; err != nil {
		t.Fatalf("seed canonical block: %v", err)
	}
	return id
}
