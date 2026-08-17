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

// TestTheCoinSetConvergesWhateverLaneImportedIt is G2 item 6.
//
// Convergence has been proved for the canonical rows. It had never been proved
// for bitcoin_utxos, and that table is the one the money lane reads: a coin is
// what a withdrawal spends and what a consolidation moves. A second row for one
// outpoint is a second spendable coin that does not exist, and the transaction
// built over it is rejected by the network with the holds already taken.
//
// The things item 6 names that this test reaches, in the order they happen here:
//
//	same-transaction overlap   live and history both import the deposit
//	completion holds           re-running a 'completed' wallet's lane imports
//	                           nothing, because the claim gate refuses it
//	outpoint identity          the coin is keyed by the stored txid spelling
//	spent/unspent state        the spend arrives and flips exactly that coin
//	cursor pullback            a replay over a spent outpoint does not resurrect it
//
// DUPLICATE PAGES ARE NOT AMONG THEM, and were once claimed here in error. A
// page genuinely delivered twice inside one walk needs a wallet the claim gate
// still admits, which is not this fixture; it is proved in duplicate_page_test.go,
// which counts the deliveries before believing its own result.
//
// The ingester is run to quiescence at every step rather than once, because a
// lane that has nothing left to do and a lane that never started look identical
// from a single call.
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

	// ── the deposit, through the live lane ─────────────────────────────────
	depositEnvelope := blockWith(depositPosition, deposit(depositPosition, depositSeed, depositSat))
	writeBitcoinLiveBlock(t, db, networkID, assetID, depositEnvelope)
	confirmBitcoinTransactions(t, db, networkID)

	drainBitcoinCoinIngester(t, db, networkID)
	outpoint := "0x" + testHash(depositSeed)
	assertBitcoinCoin(t, db, networkID, outpoint, 0, coinState{
		rows: 1, amountSat: depositSat, status: "available",
	})

	// ── the same deposit again, through history ────────────────────────────
	//
	// The FIRST call imports the deposit through the real history lane, on top of
	// the live write above: that is the same-transaction overlap this step exists
	// for, and it is what the coin assertion below is about.
	//
	// The second call is not a second delivery. Completing a job sets the wallet
	// history_sync_status='completed' (repository.go:387) and every claim requires
	// IN ('pending','running') (repository.go:140), so the fresh worker it builds
	// claims nothing, RunOnce returns processed=false on its first turn, and it
	// returns having read no block. It is kept because it is the cheap, honest
	// proof of exactly that: a lane that re-imported a completed wallet's history
	// on a bare restart would be a lane whose completion gate does not hold, and
	// this call would then change the coin below.
	//
	// The duplicate-page case — one block genuinely delivered twice inside one
	// walk — is not reachable this way and is proved in duplicate_page_test.go,
	// which counts the deliveries before believing its own result.
	importBitcoinHistory(t, db, networkID, depositPosition, depositSeed, depositEnvelope)
	importBitcoinHistory(t, db, networkID, depositPosition, depositSeed, depositEnvelope)
	confirmBitcoinTransactions(t, db, networkID)
	drainBitcoinCoinIngester(t, db, networkID)
	assertBitcoinCoin(t, db, networkID, outpoint, 0, coinState{
		rows: 1, amountSat: depositSat, status: "available",
	})

	// ── the spend ──────────────────────────────────────────────────────────
	spendEnvelope := blockWith(spendPosition, spend(spendPosition, spendSeed, depositSeed, depositSat))
	writeBitcoinLiveBlock(t, db, networkID, assetID, spendEnvelope)
	confirmBitcoinTransactions(t, db, networkID)
	drainBitcoinCoinIngester(t, db, networkID)
	assertBitcoinCoin(t, db, networkID, outpoint, 0, coinState{
		rows: 1, amountSat: depositSat, status: "spent",
	})

	// ── the funding position re-examined, after the spend ──────────────────
	//
	// This is the case that matters most, and the import call below does not
	// produce it: the wallet has been 'completed' since the first import, so this
	// third call claims no job either and reads nothing. It is left in place so
	// this step reads as the sequence it models and so a lane that re-imported a
	// completed wallet would be caught here too.
	//
	// The ReplayFrom call is what actually produces the case, and it is a direct
	// stand-in rather than a shortcut: the page writer makes exactly this call
	// from inside a real import's own transaction, pulling the trailing cursor
	// back to the oldest position the page touched (page_writer.go:95). The
	// reachable shape is a wallet ENROLLED after the fact, whose history covers a
	// transaction whose coin has since been spent — the pullback runs the coin
	// creation path again over an already-spent outpoint. A coin restored to
	// available there is money the deployment believes it can spend a second
	// time.
	//
	// TWO layers stop it, and this step reaches both: the outpoint's uniqueness
	// makes the re-creation a no-op, and behind that a status-transition CHECK
	// refuses spent -> available outright. Turning the ON CONFLICT DO NOTHING
	// into DO UPDATE SET status = 'available' does not quietly resurrect the
	// coin — PostgreSQL raises "invalid bitcoin UTXO status transition spent ->
	// available" and the lane stops. Fail-closed under a Go-side mistake.
	importBitcoinHistory(t, db, networkID, depositPosition, depositSeed, depositEnvelope)
	if err := bitcoinutxo.ReplayFrom(db, networkID, depositPosition); err != nil {
		t.Fatalf("pull the coin cursor back over the funding position: %v", err)
	}
	confirmBitcoinTransactions(t, db, networkID)
	drainBitcoinCoinIngester(t, db, networkID)
	assertBitcoinCoin(t, db, networkID, outpoint, 0, coinState{
		rows: 1, amountSat: depositSat, status: "spent",
	})

	// And no coin exists anywhere else: the foreign outputs in these blocks are
	// not this deployment's, so a lane that materialised by position rather than
	// by ownership would show up here.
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

// drainBitcoinCoinIngester runs the real ingester until it stops changing
// anything, high-water lane and replay lane alike.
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

// confirmBitcoinTransactions promotes everything the lanes have written. The
// ingester reads only confirmed transactions with canonical events, so without
// this it would find nothing and every count below would be a zero that means
// "not yet" rather than "never".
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

// writeBitcoinLiveBlock imports a block the way the live scanner does: the real
// decoder, the real canonical shape, the real writer. Only the node is a
// fixture.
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
			// A coinbase to a foreign address moves nothing this deployment
			// tracks, and the writer has nothing to file for it.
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

// importBitcoinHistory walks one transaction through the real history lane, the
// way a discovery page delivers it.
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
