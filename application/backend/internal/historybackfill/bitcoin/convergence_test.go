package bitcoin

import (
	"context"
	"testing"
	"time"

	"fiatless/internal/bitcoinutxo"
	chainbitcoin "fiatless/internal/chainsync/bitcoin"
	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/chainsync/scan"
	"fiatless/internal/historybackfill"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
	"fiatless/internal/walletallocation"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// TestHistoryLeavesABlockTheLiveScannerOwnsAlone is the live/history OVERLAP
// case at the level where the two lanes actually meet: one block row.
//
// The two lanes import the same block by design. History walks backwards from a
// frozen boundary while live owns everything above it, and the boundary is a
// height, so the block at that height is written by whichever arrives first.
// They do not write the same thing: the live scanner's row carries the finality
// the confirmation worker has promoted it to, and history writes `provisional`
// because it promotes nothing.
//
// So a history page that overwrote the row would demote a finalized block to
// provisional, and every confirmation decision downstream reads finality. That
// is the property this test proves: making recordBlocks' ON CONFLICT overwrite
// finality fails it.
//
// SCOPE. recordBlocks also fills chain_transactions.inclusion_block_id only when
// it is NULL, so a transaction the scanner already anchored keeps the scanner's
// block. That guard is NOT proved here and cannot be through this path: the
// unique index admits one row per (position, hash), so history's UPDATE would
// repoint the transaction onto the very row it already names and the outcome is
// identical either way. Removing the guard leaves this test passing. What the
// anchor assertion below does establish is that the imported transaction ends up
// on the live scanner's block and that history did not create a second row at
// that height.
func TestHistoryLeavesABlockTheLiveScannerOwnsAlone(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID, assetID := seedBitcoinNetwork(t, db)
	depositWalletID := seedQueuedDepositWallet(t, db, networkID, assetID)
	seedLiveCheckpoint(t, db, networkID)

	const overlapPosition = 900
	// The live scanner got here first: canonical AND finalized, which is a state
	// history can never produce.
	liveBlockID := seedLiveBlock(t, db, networkID, overlapPosition)

	discovery := &stubDiscovery{
		claimed: 1, tip: 2000,
		pages: []DiscoveryPage{{
			Transactions: []DiscoveredTransaction{
				{TxID: testHash(1), Height: overlapPosition, Confirmed: true},
			},
			Exhausted: true,
		}},
	}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chainbitcoin.Observation]{
		overlapPosition: blockWith(overlapPosition, deposit(overlapPosition, 1, 700_000)),
	}}

	activateDepositWallet(t, db, networkID, depositWalletID)
	ingester, err := bitcoinutxo.NewIngester(
		db, networkID, &chaincfg.TestNet3Params, bitcoinutxo.IngestConfig{})
	if err != nil {
		t.Fatalf("compose the UTXO ingester: %v", err)
	}
	advanceUTXOCursor(t, db, networkID, 1001)

	worker := newHistoryWorker(t, db, networkID, discovery, blocks)
	ctx := context.Background()
	for delivery := 0; delivery < 5; delivery++ {
		processed, runErr := worker.RunOnce(ctx)
		if runErr != nil {
			t.Fatalf("history delivery %d: %v", delivery, runErr)
		}
		if !processed {
			break
		}
	}
	if _, err := ingester.RunOnce(ctx); err != nil {
		t.Fatalf("ingest the imported history: %v", err)
	}

	// One block row at that height, still the live scanner's, still finalized.
	var block struct {
		ID       uuid.UUID `gorm:"column:id"`
		Finality string    `gorm:"column:finality"`
		Rows     int64     `gorm:"column:rows"`
	}
	if err := db.Raw(`
		SELECT id, finality,
		       (SELECT count(*) FROM chain_blocks
		         WHERE blockchain_id = ? AND position = ?) AS rows
		  FROM chain_blocks
		 WHERE blockchain_id = ? AND position = ?
		 ORDER BY created_at LIMIT 1
	`, networkID, overlapPosition, networkID, overlapPosition).Scan(&block).Error; err != nil {
		t.Fatalf("read the overlapped block: %v", err)
	}
	if block.Rows != 1 {
		t.Fatalf("height %d carries %d block rows, want the one the scanner wrote",
			overlapPosition, block.Rows)
	}
	if block.ID != liveBlockID {
		t.Fatalf("the block at %d is %s, want the live scanner's %s: history replaced "+
			"a row it has no standing to own", overlapPosition, block.ID, liveBlockID)
	}
	if block.Finality != "finalized" {
		t.Fatalf("the live scanner's finalized block came back %q; history promotes "+
			"nothing and must demote nothing, and every confirmation decision "+
			"downstream reads this column", block.Finality)
	}

	// And the imported transaction is anchored to that same block, not to a
	// second row history invented for the same height.
	var anchored uuid.UUID
	if err := db.Raw(`
		SELECT inclusion_block_id FROM chain_transactions
		 WHERE blockchain_id = ? AND inclusion_position = ?
		 LIMIT 1`, networkID, overlapPosition).Row().Scan(&anchored); err != nil {
		t.Fatalf("read the imported transaction's anchor: %v", err)
	}
	if anchored != liveBlockID {
		t.Fatalf("the transaction is anchored to %s, want the live block %s",
			anchored, liveBlockID)
	}

	// And the MONEY. Everything above is about which block row owns the height;
	// none of it would notice a second credit for the same output, which is the
	// failure an operator would actually feel. The amount is summed as well as
	// counted, because two effects each carrying half the value keep a count
	// honest and the balance wrong.
	var credit struct {
		Effects int64   `gorm:"column:effects"`
		Amount  float64 `gorm:"column:amount"`
	}
	if err := db.Raw(`
		SELECT count(*) AS effects, COALESCE(SUM(amount), 0)::float8 AS amount
		  FROM chain_effects
		 WHERE blockchain_id = ? AND address = ?
	`, networkID, walletAddress).Scan(&credit).Error; err != nil {
		t.Fatalf("read the wallet's credited effects: %v", err)
	}
	if credit.Effects != 1 {
		t.Fatalf("the wallet carries %d effects for one 700,000 sat output, want 1: "+
			"a second effect for one movement doubles the balance", credit.Effects)
	}
	if credit.Amount != 0.007 {
		t.Fatalf("credited %v BTC, want exactly 0.007 for 700,000 sat", credit.Amount)
	}
}

// seedLiveBlock writes the row a live scanner leaves behind: canonical and
// promoted past provisional, which history by contract never writes.
func seedLiveBlock(
	t *testing.T, db *gorm.DB, networkID uuid.UUID, position uint64,
) uuid.UUID {
	t.Helper()
	blockID := uuid.New()
	if err := db.Exec(`
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, 'canonical', 'finalized', now(), now())`,
		blockID, networkID, position,
		"0x"+testHash(byte(position)), "0x"+testHash(byte(position-1)),
		time.Unix(1700000000, 0).UTC()).Error; err != nil {
		t.Fatalf("seed the live scanner's block: %v", err)
	}
	return blockID
}

// activateDepositWallet runs the real allocation so the wallet's history job is
// enqueued by the production hook rather than written by hand.
func activateDepositWallet(
	t *testing.T, db *gorm.DB, networkID, depositWalletID uuid.UUID,
) {
	t.Helper()
	enqueuer, err := historybackfill.NewActivationEnqueuer(
		ActivationPlan(networkID, time.Minute, 5))
	if err != nil {
		t.Fatalf("compose the Bitcoin history activation plan: %v", err)
	}
	allocations, err := walletallocation.NewSQLStore(db, enqueuer)
	if err != nil {
		t.Fatalf("compose the allocation store: %v", err)
	}
	ctx := context.Background()
	job, err := allocations.Claim(ctx, "overlap-test", []uuid.UUID{networkID}, time.Minute)
	if err != nil || job == nil {
		t.Fatalf("claim the queued deposit wallet: %v (job %v)", err, job)
	}
	if err := allocations.Complete(ctx, *job, walletallocation.Allocation{
		WalletID: depositWalletID, Address: walletAddress, ActualAddressType: "bech32",
	}); err != nil {
		t.Fatalf("activate the deposit wallet: %v", err)
	}
}

// TestLiveAndHistoryImportTheSameBitcoinTransactionExactlyOnce is the TRUE
// two-lane overlap Bitcoin did not have (R1).
//
// TestHistoryLeavesABlockTheLiveScannerOwnsAlone above proves history credits
// exactly once into a block the live scanner OWNS — the live side there seeds
// only the block row, never the transaction. That leaves the question this test
// asks unanswered: when BOTH lanes import the same transaction, is there one
// effect set or two? A second effect for one output doubles the wallet's
// balance, and both rows are individually well formed.
//
// Same construction as the Tron and XRPL convergence tests, and the same two
// guards, because a convergence test that cannot tell "once" from "never" is
// worthless: the summed amount is asserted, and chain_event_observations must
// carry BOTH a node and an indexer sighting of the one event.
func TestLiveAndHistoryImportTheSameBitcoinTransactionExactlyOnce(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID, assetID := seedBitcoinNetwork(t, db)
	depositWalletID := seedQueuedDepositWallet(t, db, networkID, assetID)
	seedLiveCheckpoint(t, db, networkID)
	ctx := context.Background()

	// Ownership first: an effect written before the link exists is dropped, and
	// this test would pass having credited nothing.
	activateDepositWallet(t, db, networkID, depositWalletID)

	const overlapPosition = 900
	observation := deposit(overlapPosition, 1, 700_000)
	envelope := blockWith(overlapPosition, observation)

	decoder, err := chainbitcoin.NewDecoder(chainbitcoin.Asset{ChainAssetID: assetID})
	if err != nil {
		t.Fatalf("compose a decoder: %v", err)
	}
	decoded, err := decoder.Decode(observation)
	if err != nil {
		t.Fatalf("decode the observation: %v", err)
	}

	// ── The live lane writes the TRANSACTION, not just its block ────────────
	writer, err := canonical.NewWriter(
		db, canonical.WithAddressMode(networkID, canonical.AddressExact))
	if err != nil {
		t.Fatalf("compose the canonical writer: %v", err)
	}
	shape, err := scan.CanonicalTransaction(
		decoded, nil, &envelope.BlockTime, "bitcoin-node:block:"+envelope.Hash)
	if err != nil {
		t.Fatalf("build the live transaction shape: %v", err)
	}
	blockID := seedLiveBlockAt(
		t, db, networkID, shape.Block.Position, shape.Block.Hash, envelope.BlockTime)
	liveTransaction, err := scan.CanonicalTransaction(
		decoded, &blockID, &envelope.BlockTime, "bitcoin-node:block:"+envelope.Hash)
	if err != nil {
		t.Fatalf("build the live transaction: %v", err)
	}
	if _, err := writer.Write(ctx, canonical.Batch{
		BlockchainID: networkID, AllowlistRevision: 1,
		Source: models.ChainEventSourceNode, Provider: "bitcoin-node",
		Status: models.ChainEventStatusObserved, Finality: models.ChainFinalityProvisional,
		ObservedAt: time.Now().UTC(), Transactions: []canonical.Transaction{liveTransaction},
	}); err != nil {
		t.Fatalf("write the live batch: %v", err)
	}

	live := countBitcoinCanonicalRows(t, db, networkID)
	if live.transactions != 1 || live.credited != 0.007 {
		t.Fatalf("the live write produced %+v; the fixture is not a real 700,000 "+
			"sat deposit, so any convergence conclusion would be vacuous", live)
	}

	// ── History walks the SAME transaction through the real lane ────────────
	discovery := &stubDiscovery{
		claimed: 1, tip: 2000,
		pages: []DiscoveryPage{{
			Transactions: []DiscoveredTransaction{
				{TxID: testHash(1), Height: overlapPosition, Confirmed: true},
			},
			Exhausted: true,
		}},
	}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chainbitcoin.Observation]{
		overlapPosition: envelope,
	}}
	worker := newHistoryWorker(t, db, networkID, discovery, blocks)
	for delivery := 0; delivery < 5; delivery++ {
		processed, runErr := worker.RunOnce(ctx)
		if runErr != nil {
			t.Fatalf("history delivery %d: %v", delivery, runErr)
		}
		if !processed {
			break
		}
	}

	// Both sightings on the one event. A fetch is not an import, and a recognised
	// duplicate inserts no new event row, so counting events would prove nothing
	// in either direction — the observation pair proves history reached the
	// writer AND that the lanes collapsed onto a single event.
	var observations []models.ChainEventObservation
	if err := db.Where("blockchain_id = ?", networkID).
		Order("source").Find(&observations).Error; err != nil {
		t.Fatalf("read chain event observations: %v", err)
	}
	sources := map[models.ChainEventSource]int{}
	for _, o := range observations {
		sources[o.Source]++
	}
	if sources[models.ChainEventSourceIndexer] == 0 {
		t.Fatalf("history recorded no indexer observation (sources=%v), so it "+
			"imported nothing and the counts below prove nothing", sources)
	}
	if sources[models.ChainEventSourceNode] == 0 {
		t.Fatalf("no node observation survived (sources=%v)", sources)
	}

	after := countBitcoinCanonicalRows(t, db, networkID)
	if after != live {
		t.Fatalf("importing the same transaction through both lanes changed the "+
			"canonical rows: %+v -> %+v; a second effect for one output doubles "+
			"the wallet's balance", live, after)
	}
}

type bitcoinCanonicalCounts struct {
	transactions int64
	events       int64
	effects      int64
	credited     float64
}

func countBitcoinCanonicalRows(
	t *testing.T, db *gorm.DB, networkID uuid.UUID,
) bitcoinCanonicalCounts {
	t.Helper()
	var counts bitcoinCanonicalCounts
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

// seedLiveBlockAt is seedLiveBlock with the hash the DECODER produced rather
// than the one the fixture would guess. chain_transactions has a CHECK tying its
// inclusion to the cited block's exact position and hash, so a NODE batch has to
// cite this row precisely.
func seedLiveBlockAt(
	t *testing.T, db *gorm.DB, networkID uuid.UUID,
	position int64, hash string, blockTime time.Time,
) uuid.UUID {
	t.Helper()
	blockID := uuid.New()
	if err := db.Exec(`
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, 'canonical', 'provisional', now(), now())`,
		blockID, networkID, position, hash,
		"0x"+testHash(byte(position-1)), blockTime).Error; err != nil {
		t.Fatalf("seed the live block: %v", err)
	}
	return blockID
}
