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

// History writes 'provisional' and must not overwrite the live scanner's finalized block row. It
// cannot prove recordBlocks' NULL-only anchor guard: one row per (position, hash) makes both paths equal.
func TestHistoryLeavesABlockTheLiveScannerOwnsAlone(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID, assetID := seedBitcoinNetwork(t, db)
	depositWalletID := seedQueuedDepositWallet(t, db, networkID, assetID)
	seedLiveCheckpoint(t, db, networkID)

	const overlapPosition = 900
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

	// Sum as well as count: two half-value effects keep the count right and the balance wrong.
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

// seedLiveBlock writes a finalized row, a state history never produces.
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

// A convergence test must tell "once" from "never": it asserts the summed amount and both sightings.
func TestLiveAndHistoryImportTheSameBitcoinTransactionExactlyOnce(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID, assetID := seedBitcoinNetwork(t, db)
	depositWalletID := seedQueuedDepositWallet(t, db, networkID, assetID)
	seedLiveCheckpoint(t, db, networkID)
	ctx := context.Background()

	// Ownership first: an effect written before the link exists is dropped.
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

	// Counting events proves nothing (a duplicate inserts no row); both sightings on one event do.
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

// Uses the decoder's hash: a CHECK ties a node transaction's inclusion to the block's exact position and hash.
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

// One coin per outpoint whichever lane imported it. Duplicate pages: see duplicate_page_test.go.
func TestTheCoinSetConvergesWhateverLaneImportedIt(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID, assetID := seedBitcoinNetwork(t, db)
	depositWalletID := seedQueuedDepositWallet(t, db, networkID, assetID)
	seedLiveCheckpoint(t, db, networkID)
	activateDepositWallet(t, db, networkID, depositWalletID)

	const (
		depositPosition = 900
		spendPosition   = 905
		depositSat      = 700_000
		depositSeed     = 1
		spendSeed       = 2
	)

	depositEnvelope := blockWith(depositPosition, deposit(depositPosition, depositSeed, depositSat))
	writeBitcoinLiveBlock(t, db, networkID, assetID, depositEnvelope)
	confirmBitcoinTransactions(t, db, networkID)

	drainBitcoinCoinIngester(t, db, networkID)
	outpoint := "0x" + testHash(depositSeed)
	assertBitcoinCoin(t, db, networkID, outpoint, 0, coinState{
		rows: 1, amountSat: depositSat, status: "available",
	})

	// The second import claims nothing: the wallet is 'completed' after the first. It stays to catch a
	// lane that re-imports a completed wallet.
	importBitcoinHistory(t, db, networkID, depositPosition, depositSeed, depositEnvelope)
	importBitcoinHistory(t, db, networkID, depositPosition, depositSeed, depositEnvelope)
	confirmBitcoinTransactions(t, db, networkID)
	drainBitcoinCoinIngester(t, db, networkID)
	assertBitcoinCoin(t, db, networkID, outpoint, 0, coinState{
		rows: 1, amountSat: depositSat, status: "available",
	})

	spendEnvelope := blockWith(spendPosition, spend(spendPosition, spendSeed, depositSeed, depositSat))
	writeBitcoinLiveBlock(t, db, networkID, assetID, spendEnvelope)
	confirmBitcoinTransactions(t, db, networkID)
	drainBitcoinCoinIngester(t, db, networkID)
	assertBitcoinCoin(t, db, networkID, outpoint, 0, coinState{
		rows: 1, amountSat: depositSat, status: "spent",
	})

	// This import claims nothing either; ReplayFrom stands in for the page writer's pullback. Replaying
	// over a spent outpoint must not resurrect it: uniqueness and the status CHECK both refuse.
	importBitcoinHistory(t, db, networkID, depositPosition, depositSeed, depositEnvelope)
	if err := bitcoinutxo.ReplayFrom(db, networkID, depositPosition); err != nil {
		t.Fatalf("pull the coin cursor back over the funding position: %v", err)
	}
	confirmBitcoinTransactions(t, db, networkID)
	drainBitcoinCoinIngester(t, db, networkID)
	assertBitcoinCoin(t, db, networkID, outpoint, 0, coinState{
		rows: 1, amountSat: depositSat, status: "spent",
	})

	var total int64
	if err := db.Raw(`SELECT count(*) FROM bitcoin_utxos WHERE blockchain_id = ?`,
		networkID).Row().Scan(&total); err != nil {
		t.Fatalf("count the coin set: %v", err)
	}
	if total != 1 {
		t.Fatalf("the coin set holds %d rows, want the one deposit output; a coin "+
			"on somebody else's address is money this deployment cannot sign for",
			total)
	}
}

type coinState struct {
	rows      int64
	amountSat int64
	status    string
}

func assertBitcoinCoin(
	t *testing.T, db *gorm.DB, networkID uuid.UUID,
	txid string, vout int, want coinState,
) {
	t.Helper()
	var got coinState
	if err := db.Raw(`
		SELECT (SELECT count(*) FROM bitcoin_utxos
		         WHERE blockchain_id = ? AND txid = ? AND vout = ?) AS rows,
		       coalesce((SELECT amount_sat FROM bitcoin_utxos
		                  WHERE blockchain_id = ? AND txid = ? AND vout = ?
		                  ORDER BY id LIMIT 1), -1) AS amount_sat,
		       coalesce((SELECT status::text FROM bitcoin_utxos
		                  WHERE blockchain_id = ? AND txid = ? AND vout = ?
		                  ORDER BY id LIMIT 1), 'missing') AS status
	`, networkID, txid, vout, networkID, txid, vout, networkID, txid, vout).
		Row().Scan(&got.rows, &got.amountSat, &got.status); err != nil {
		t.Fatalf("read the coin at %s:%d: %v", txid, vout, err)
	}
	if got != want {
		t.Fatalf("the coin at %s:%d is %+v, want %+v", txid, vout, got, want)
	}
}

// Drained, not run once: an idle lane and one that never started look the same after one call.
func drainBitcoinCoinIngester(t *testing.T, db *gorm.DB, networkID uuid.UUID) {
	t.Helper()
	ingester, err := bitcoinutxo.NewIngester(
		db, networkID, &chaincfg.SigNetParams, bitcoinutxo.IngestConfig{})
	if err != nil {
		t.Fatalf("compose the coin ingester: %v", err)
	}
	for pass := 0; pass < 20; pass++ {
		result, err := ingester.RunOnce(context.Background())
		if err != nil {
			t.Fatalf("coin ingestion pass %d: %v", pass, err)
		}
		if result.FromPosition == result.ToPosition &&
			result.CoinsCreated == 0 && result.CoinsSpent == 0 {
			return
		}
	}
	t.Fatal("the coin ingester never settled")
}

// The ingester reads only confirmed transactions, so without this every count is a meaningless zero.
func confirmBitcoinTransactions(t *testing.T, db *gorm.DB, networkID uuid.UUID) {
	t.Helper()
	if err := db.Exec(`
		UPDATE chain_blocks SET status = 'canonical', finality = 'finalized',
		       updated_at = now()
		 WHERE blockchain_id = ?`, networkID).Error; err != nil {
		t.Fatalf("finalize the blocks: %v", err)
	}
	if err := db.Exec(`
		UPDATE chain_events SET status = 'canonical', finality = 'finalized',
		       updated_at = now()
		 WHERE blockchain_id = ? AND status <> 'orphaned'`, networkID).Error; err != nil {
		t.Fatalf("promote the events: %v", err)
	}
	if err := db.Exec(`
		UPDATE chain_transactions
		   SET state = 'confirmed',
		       current_confirmation_count = required_confirmation_count,
		       remaining_confirmation_count = 0, progress_percent = 100,
		       confirmed_at = now(), confirmation_calculated_at = now(),
		       scanner_stale = false, updated_at = now()
		 WHERE blockchain_id = ? AND state IN ('detected', 'confirming')`,
		networkID).Error; err != nil {
		t.Fatalf("confirm the transactions: %v", err)
	}
}

func writeBitcoinLiveBlock(
	t *testing.T, db *gorm.DB, networkID, assetID uuid.UUID,
	envelope scan.BlockEnvelope[chainbitcoin.Observation],
) {
	t.Helper()
	decoder, err := chainbitcoin.NewDecoder(chainbitcoin.Asset{ChainAssetID: assetID})
	if err != nil {
		t.Fatalf("compose a decoder: %v", err)
	}
	writer, err := canonical.NewWriter(
		db, canonical.WithAddressMode(networkID, canonical.AddressExact))
	if err != nil {
		t.Fatalf("compose the canonical writer: %v", err)
	}

	var blockID uuid.UUID
	transactions := make([]canonical.Transaction, 0, len(envelope.Observations))
	for _, observation := range envelope.Observations {
		decoded, decodeErr := decoder.Decode(observation)
		if decodeErr != nil {
			t.Fatalf("decode %s: %v", observation.TxID, decodeErr)
		}
		if len(decoded.Events) == 0 {
			// A coinbase to a foreign address carries nothing to file.
			continue
		}
		if blockID == uuid.Nil {
			shape, shapeErr := scan.CanonicalTransaction(
				decoded, nil, &envelope.BlockTime, "bitcoin-node:block:"+envelope.Hash)
			if shapeErr != nil {
				t.Fatalf("build the live transaction shape: %v", shapeErr)
			}
			blockID = seedLiveBlockAt(
				t, db, networkID, shape.Block.Position, shape.Block.Hash, envelope.BlockTime)
		}
		transaction, txErr := scan.CanonicalTransaction(
			decoded, &blockID, &envelope.BlockTime, "bitcoin-node:block:"+envelope.Hash)
		if txErr != nil {
			t.Fatalf("build the live transaction: %v", txErr)
		}
		transactions = append(transactions, transaction)
	}
	if len(transactions) == 0 {
		t.Fatalf("block %d carried nothing this deployment tracks; the fixture "+
			"proves nothing", envelope.Position)
	}
	if _, err := writer.Write(context.Background(), canonical.Batch{
		BlockchainID: networkID, AllowlistRevision: 1,
		Source: models.ChainEventSourceNode, Provider: "bitcoin-node",
		Status: models.ChainEventStatusObserved, Finality: models.ChainFinalityProvisional,
		ObservedAt: time.Now().UTC(), Transactions: transactions,
	}); err != nil {
		t.Fatalf("write the live batch for block %d: %v", envelope.Position, err)
	}
}

func importBitcoinHistory(
	t *testing.T, db *gorm.DB, networkID uuid.UUID,
	position uint64, seed byte, envelope scan.BlockEnvelope[chainbitcoin.Observation],
) {
	t.Helper()
	discovery := &stubDiscovery{
		claimed: 1, tip: 2000,
		pages: []DiscoveryPage{{
			Transactions: []DiscoveredTransaction{
				{TxID: testHash(seed), Height: int64(position), Confirmed: true},
			},
			Exhausted: true,
		}},
	}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chainbitcoin.Observation]{
		position: envelope,
	}}
	worker := newHistoryWorker(t, db, networkID, discovery, blocks)
	for delivery := 0; delivery < 5; delivery++ {
		processed, err := worker.RunOnce(context.Background())
		if err != nil {
			t.Fatalf("history delivery %d: %v", delivery, err)
		}
		if !processed {
			return
		}
	}
}
