package bitcoin

import (
	"context"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/bitcoinutxo"
	chainbitcoin "github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

func enrollDepositWallet(
	t *testing.T, db *gorm.DB, networkID, depositWalletID uuid.UUID,
) {
	t.Helper()
	enqueuer, err := historybackfill.NewEnrollmentEnqueuer(
		EnrollmentPlan(networkID, time.Minute, 5))
	if err != nil {
		t.Fatalf("compose the Bitcoin history activation plan: %v", err)
	}
	ctx := context.Background()
	testutil.SetCreationFloor(t, db, depositWalletID)
	if enrolled, err := enqueuer.EnqueueExistingWallets(ctx, db, []uuid.UUID{networkID}, 1); err != nil || enrolled.Processed != 1 {
		t.Fatalf("enroll the deposit wallet's history: %+v, %v", enrolled, err)
	}
}

// A convergence test must tell "once" from "never": it asserts the summed amount and a finished walk.
func TestLiveAndHistoryImportTheSameBitcoinTransactionExactlyOnce(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID, assetID := seedBitcoinNetwork(t, db)
	depositWalletID := seedDepositWallet(t, db, networkID)
	seedLiveCheckpoint(t, db, networkID)
	ctx := context.Background()

	// Ownership first: an effect written before the link exists is dropped.
	enrollDepositWallet(t, db, networkID, depositWalletID)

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
		decoded, nil, &envelope.BlockTime)
	if err != nil {
		t.Fatalf("build the live transaction shape: %v", err)
	}
	blockID := seedLiveBlockAt(
		t, db, networkID, shape.Block.Position, shape.Block.Hash, envelope.BlockTime)
	liveTransaction, err := scan.CanonicalTransaction(
		decoded, &blockID, &envelope.BlockTime)
	if err != nil {
		t.Fatalf("build the live transaction: %v", err)
	}
	if _, err := writer.Write(ctx, canonical.Batch{
		BlockchainID: networkID, AllowlistRevision: 1,
		Source: models.ChainEventSourceNode, Provider: "bitcoin-node",
		Status: models.ChainEventStatusObserved, Finality: models.ChainFinalityProvisional,
		Transactions: []canonical.Transaction{liveTransaction},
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
	for delivery := range 5 {
		processed, runErr := worker.RunOnce(ctx)
		if runErr != nil {
			t.Fatalf("history delivery %d: %v", delivery, runErr)
		}
		if !processed {
			break
		}
	}

	var deposit models.DepositWallet
	if err := db.First(&deposit, "id = ?", depositWalletID).Error; err != nil {
		t.Fatalf("read the deposit wallet: %v", err)
	}
	if deposit.HistorySyncStatus != models.DepositHistorySyncStatusCompleted {
		t.Fatalf("history_sync_status = %q, want completed", deposit.HistorySyncStatus)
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
			status, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, 'canonical', now(), now())`,
		blockID, networkID, position, hash,
		testHash(byte(position-1)), blockTime).Error; err != nil {
		t.Fatalf("seed the live block: %v", err)
	}
	return blockID
}

// One coin per outpoint whichever lane imported it. Duplicate pages: see duplicate_page_test.go.
func TestTheCoinSetConvergesWhateverLaneImportedIt(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID, assetID := seedBitcoinNetwork(t, db)
	depositWalletID := seedDepositWallet(t, db, networkID)
	seedLiveCheckpoint(t, db, networkID)
	enrollDepositWallet(t, db, networkID, depositWalletID)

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
	outpoint := testHash(depositSeed)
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

// A run of the coin lane over the first wallet's history is in flight as the second wallet's page commits: the page waits
// for it, since the run is about to take the cursor past the page's deposit.
func TestASecondWalletsPageBesideACoinRunInFlightBecomesACoin(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	networkID, _ := seedBitcoinNetwork(t, db)
	first := seedDepositWallet(t, db, networkID)
	seedLiveCheckpoint(t, db, networkID)
	advanceUTXOCursor(t, db, networkID, 1001)
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chainbitcoin.Observation]{
		800: blockWith(800, deposit(800, 1, 700_000)),
		900: blockWith(900, deposit(900, 2, 400_000)),
		950: blockWith(950, deposit(950, 3, 500_000)),
	}}
	blocks.blocks[900].Observations[1].Outputs[0].Address = secondWalletAddress
	historyOf := func(found ...DiscoveredTransaction) *historybackfill.Worker {
		return newHistoryWorker(t, db, networkID, &stubDiscovery{claimed: int64(len(found)), tip: 2000,
			pages: []DiscoveryPage{{Transactions: found, Exhausted: true}}}, blocks)
	}
	enrollDepositWallet(t, db, networkID, first)
	if _, err := historyOf(DiscoveredTransaction{TxID: testHash(3), Height: 950, Confirmed: true},
		DiscoveredTransaction{TxID: testHash(1), Height: 800, Confirmed: true}).RunOnce(t.Context()); err != nil {
		t.Fatalf("the first wallet's page: %v", err)
	}
	confirmImportedTransactions(t, db, networkID)

	second := uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path)
		SELECT ?, ?, meta_id, 2, 'm/84''/1''/0''/0/2' FROM wallets WHERE id = ?`, second, secondWalletAddress, first)
	testutil.MustExec(t, db, `
		INSERT INTO deposit_wallets (id, blockchain_id, wallet_id, external_id, actual_address_type, address, status,
		       history_sync_status, requested_by)
		VALUES (?, ?, ?, 'second', 'bech32', ?, 'active', 'pending', 'history-reachability-test')`,
		second, networkID, second, secondWalletAddress)
	enrollDepositWallet(t, db, networkID, second)
	secondPage := historyOf(DiscoveredTransaction{TxID: testHash(2), Height: 900, Confirmed: true})
	ingester, err := bitcoinutxo.NewIngester(db, networkID, &chaincfg.SigNetParams, bitcoinutxo.IngestConfig{})
	if err != nil {
		t.Fatal(err)
	}

	busy := db.Begin()
	t.Cleanup(func() { busy.Rollback() })
	testutil.MustExec(t, busy, `LOCK TABLE bitcoin_utxos IN SHARE MODE`)
	ran, paged := make(chan error, 1), make(chan error, 1)
	go func() {
		_, err := ingester.RunOnce(t.Context())
		ran <- err
	}()
	testutil.WaitForLockWait(t, db, "INSERT INTO bitcoin_utxos")
	go func() {
		_, err := secondPage.RunOnce(t.Context())
		paged <- err
	}()
	testutil.WaitForLockWait(t, db, "SET replay_position = LEAST")
	if err := busy.Commit().Error; err != nil {
		t.Fatal(err)
	}
	if err := <-ran; err != nil {
		t.Fatalf("the coin run: %v", err)
	}
	if err := <-paged; err != nil {
		t.Fatalf("the second wallet's page: %v", err)
	}
	confirmImportedTransactions(t, db, networkID)
	drainUTXOLane(t, db, networkID, ingester)
	for seed, sats := range map[byte]int64{1: 700_000, 2: 400_000, 3: 500_000} {
		assertBitcoinCoin(t, db, networkID, testHash(seed), 0, coinState{rows: 1, amountSat: sats, status: "available"})
	}
}

// A reorg took the deposit back and the scanner keeps no row of its new block, so the walk records it: the first walk
// already makes the deposit one coin.
func TestTheFirstWalkReincludesARevertedDepositInABlockWithoutARow(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID, assetID := seedBitcoinNetwork(t, db)
	depositWalletID := seedDepositWallet(t, db, networkID)
	seedLiveCheckpoint(t, db, networkID)
	enrollDepositWallet(t, db, networkID, depositWalletID)

	writeBitcoinLiveBlock(t, db, networkID, assetID, blockWith(900, deposit(900, 1, 700_000)))
	for _, rewind := range []string{
		`UPDATE chain_transactions SET state = 'reverted', inclusion_block_id = NULL, inclusion_position = NULL,
		        inclusion_block_hash = NULL, required_position = NULL, reverted_at = now() WHERE blockchain_id = ?`,
		`UPDATE chain_events SET status = 'orphaned' WHERE blockchain_id = ?`,
		`UPDATE chain_blocks SET status = 'orphaned' WHERE blockchain_id = ?`,
	} {
		testutil.MustExec(t, db, rewind, networkID)
	}

	importBitcoinHistory(t, db, networkID, 910, 1, blockWith(910, deposit(910, 1, 700_000)))
	confirmBitcoinTransactions(t, db, networkID)
	drainBitcoinCoinIngester(t, db, networkID)
	assertBitcoinCoin(t, db, networkID, testHash(1), 0, coinState{rows: 1, amountSat: 700_000, status: "available"})
	var position int64
	if err := db.Raw(`SELECT block.position FROM chain_transactions AS deposit
		JOIN chain_blocks AS block ON block.id = deposit.inclusion_block_id
		WHERE deposit.blockchain_id = ? AND deposit.tx_hash = ?`, networkID, testHash(1)).Row().
		Scan(&position); err != nil || position != 910 {
		t.Fatalf("the deposit is anchored in block %d (%v), want the walk's 910", position, err)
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
	for pass := range 20 {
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
		UPDATE chain_blocks SET status = 'canonical', updated_at = now()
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
				decoded, nil, &envelope.BlockTime)
			if shapeErr != nil {
				t.Fatalf("build the live transaction shape: %v", shapeErr)
			}
			blockID = seedLiveBlockAt(
				t, db, networkID, shape.Block.Position, shape.Block.Hash, envelope.BlockTime)
		}
		transaction, txErr := scan.CanonicalTransaction(
			decoded, &blockID, &envelope.BlockTime)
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
		Transactions: transactions,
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
	for delivery := range 5 {
		processed, err := worker.RunOnce(context.Background())
		if err != nil {
			t.Fatalf("history delivery %d: %v", delivery, err)
		}
		if !processed {
			return
		}
	}
}
