package solana

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/chainsync/scan"
	chainsolana "fiatless/internal/chainsync/solana"
	"fiatless/internal/historybackfill"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
	"fiatless/internal/walletallocation"
)

// TestLiveAndHistoryImportAnOverlapExactlyOnce is the convergence property the
// whole two-lane design depends on, and the one it is easiest to be wrong about
// silently.
//
// History and live are supposed to meet exactly at the frozen boundary, but they
// overlap in practice on every path that matters: a resumed wallet freezes a NEW
// boundary at today's checkpoint, so the range the live scanner already covered
// is imported a second time. If that second import created a second event or a
// second effect, the wallet's balance would double — and it would double
// silently, because both rows are individually well formed.
//
// So the same transaction is written by BOTH lanes, and the assertion is on
// counts: one transaction, one event, one effect.
func TestLiveAndHistoryImportAnOverlapExactlyOnce(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID, assetID := seedSolanaNetwork(t, db)
	depositWalletID := seedQueuedDepositWallet(t, db, networkID, assetID)
	seedLiveCheckpoint(t, db, networkID)
	ctx := context.Background()

	// A real deposit at slot 900, exactly as the live scanner would have seen it.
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

	// Activate the wallet first: ownership links must exist BEFORE the effect is
	// written, or the credit is silently dropped and this test would pass for the
	// wrong reason.
	enqueuer, err := historybackfill.NewActivationEnqueuer(ActivationPlan(networkID, time.Minute, 5, false))
	if err != nil {
		t.Fatalf("compose the activation plan: %v", err)
	}
	allocations, err := walletallocation.NewSQLStore(db, enqueuer)
	if err != nil {
		t.Fatalf("compose the allocation store: %v", err)
	}
	job, err := allocations.Claim(ctx, "convergence-test", []uuid.UUID{networkID}, time.Minute)
	if err != nil || job == nil {
		t.Fatalf("claim the queued deposit wallet: %v (job %v)", err, job)
	}
	if err := allocations.Complete(ctx, *job, walletallocation.Allocation{
		WalletID: depositWalletID, Address: walletAddress, ActualAddressType: "solana_base58",
	}); err != nil {
		t.Fatalf("activate the deposit wallet: %v", err)
	}

	writer, err := canonical.NewWriter(
		db, canonical.WithAddressMode(networkID, canonical.AddressExact))
	if err != nil {
		t.Fatalf("compose the canonical writer: %v", err)
	}
	// The block row has to carry the coordinates the DECODER produced, not the
	// raw wire ones: chain_transactions has a CHECK tying its inclusion to the
	// cited block's exact position and hash.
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

	// Now history walks the SAME slot, through the real adapter, the real store
	// and the real canonical page writer.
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

// TestADuplicatePageDeliversTheSameRowsOnce. A lease can expire mid-delivery and
// the page is then re-fetched and re-committed by whichever replica claims next.
// Every canonical row must be recognised rather than re-created; the cursor must
// end where it would have anyway.
func TestADuplicatePageDeliversTheSameRowsOnce(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID, assetID := seedSolanaNetwork(t, db)
	depositWalletID := seedQueuedDepositWallet(t, db, networkID, assetID)
	seedLiveCheckpoint(t, db, networkID)
	ctx := context.Background()

	enqueuer, err := historybackfill.NewActivationEnqueuer(ActivationPlan(networkID, time.Minute, 5, false))
	if err != nil {
		t.Fatalf("compose the activation plan: %v", err)
	}
	allocations, err := walletallocation.NewSQLStore(db, enqueuer)
	if err != nil {
		t.Fatalf("compose the allocation store: %v", err)
	}
	job, err := allocations.Claim(ctx, "duplicate-test", []uuid.UUID{networkID}, time.Minute)
	if err != nil || job == nil {
		t.Fatalf("claim the queued deposit wallet: %v (job %v)", err, job)
	}
	if err := allocations.Complete(ctx, *job, walletallocation.Allocation{
		WalletID: depositWalletID, Address: walletAddress, ActualAddressType: "solana_base58",
	}); err != nil {
		t.Fatalf("activate the deposit wallet: %v", err)
	}

	observation := transferObservation(900, otherAddress, walletAddress, 0x56)
	// The SAME slot on two consecutive pages: this is what a redelivered page
	// looks like from the store's side.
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
	// credited is the wallet's net position in SOL. Counting rows alone would
	// miss the failure that matters: two well-formed effects for one on-chain
	// movement, which reads as a doubled balance everywhere downstream.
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

// seedCanonicalBlock stands in for the live scanner's block write. A NODE batch
// must cite an authoritative block row; an indexer batch must not, which is
// exactly the asymmetry that makes this overlap test meaningful.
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
		Status: models.ChainBlockStatusCanonical, Finality: models.ChainFinalityProvisional,
		Metadata: datatypes.JSON([]byte(`{}`)),
	}).Error; err != nil {
		t.Fatalf("seed canonical block: %v", err)
	}
	return id
}
