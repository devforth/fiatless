package bitcoin

import (
	"context"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"fiatless/internal/bitcoinutxo"
	chainbitcoin "fiatless/internal/chainsync/bitcoin"
	bitcoinlive "fiatless/internal/chainsync/bitcoin/live"
	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/chainsync/scan"
	"fiatless/internal/historybackfill"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
	"fiatless/internal/walletallocation"
)

// defaultProjectID is seeded by migration 8.
var defaultProjectID = uuid.MustParse("00000000-0000-0000-0000-000000000001")

// TestAPreCutoverWalletReachesItsExactOutpoints is this lane's whole claim, end
// to end, through the real allocation hook, the real registry, the real SQL
// store and the real UTXO ingester.
//
// It is written as one test rather than four because every seam between those
// parts fails SILENTLY, and each failure looks exactly like the wallet simply
// having no history:
//
//   - a job enqueued under a (provider, stream) no adapter serves is never
//     claimed, so history_sync_status stays 'pending' and every consolidation
//     query skips the wallet forever;
//   - a page written through the shared canonical writer alone lands below the
//     UTXO lane's monotonic cursor and is never materialised, so the wallet is
//     credited and holds no spendable outpoint;
//   - a spend imported before the deposit that funded it marks nothing, so the
//     wallet appears to hold a coin the chain took years ago.
//
// The fixture is deliberately the awkward case: the wallet received two coins
// before the cutover and spent one of them, and Esplora serves all three
// newest-first, so the spend arrives before the deposit it consumed.
func TestAPreCutoverWalletReachesItsExactOutpoints(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID, assetID := seedBitcoinNetwork(t, db)
	depositWalletID := seedQueuedDepositWallet(t, db, networkID, assetID)
	seedLiveCheckpoint(t, db, networkID)

	const boundaryPosition = 1000
	// Newest first, exactly as /address/:addr/txs/chain returns: the spend, then
	// the coin it consumed, then an untouched coin. One row is above the frozen
	// boundary and belongs to live scanning.
	discovery := &stubDiscovery{
		claimed: 4, tip: 2000,
		pages: []DiscoveryPage{{
			Transactions: []DiscoveredTransaction{
				{TxID: testHash(9), Height: 1500, Confirmed: true},
				{TxID: testHash(3), Height: 950, Confirmed: true},
				{TxID: testHash(1), Height: 900, Confirmed: true},
				{TxID: testHash(2), Height: 800, Confirmed: true},
			},
			Exhausted: true,
		}},
	}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chainbitcoin.Observation]{
		800:  blockWith(800, deposit(800, 2, 400_000)),
		900:  blockWith(900, deposit(900, 1, 700_000)),
		950:  blockWith(950, spend(950, 3, 1, 700_000)),
		1500: blockWith(1500, deposit(1500, 9, 100_000)),
	}}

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
	job, err := allocations.Claim(ctx, "reachability-test", []uuid.UUID{networkID}, time.Minute)
	if err != nil || job == nil {
		t.Fatalf("claim the queued deposit wallet: %v (job %v)", err, job)
	}
	if err := allocations.Complete(ctx, *job, walletallocation.Allocation{
		WalletID: depositWalletID, Address: walletAddress, ActualAddressType: "bech32",
	}); err != nil {
		t.Fatalf("activate the deposit wallet: %v", err)
	}

	var enqueued []models.HistoryBackfillJob
	if err := db.Where("deposit_wallet_id = ?", depositWalletID).Find(&enqueued).Error; err != nil {
		t.Fatalf("read the enqueued history jobs: %v", err)
	}
	if len(enqueued) != 1 {
		t.Fatalf("history jobs = %d, want exactly one Bitcoin stream", len(enqueued))
	}
	if enqueued[0].Provider != ProviderEsplora || enqueued[0].Stream != StreamHistory {
		t.Fatalf("enqueued %s/%s, want this adapter's %s/%s",
			enqueued[0].Provider, enqueued[0].Stream, ProviderEsplora, StreamHistory)
	}

	// The live scanner has already carried the UTXO lane's monotonic cursor past
	// every historical height, which is the whole difficulty: a pre-cutover
	// wallet's coins are mined below wherever the deployment currently is.
	ingester, err := bitcoinutxo.NewIngester(
		db, networkID, &chaincfg.TestNet3Params, bitcoinutxo.IngestConfig{})
	if err != nil {
		t.Fatalf("compose the UTXO ingester: %v", err)
	}
	advanceUTXOCursor(t, db, networkID, boundaryPosition+1)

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

	var deposit models.DepositWallet
	if err := db.First(&deposit, "id = ?", depositWalletID).Error; err != nil {
		t.Fatalf("read the deposit wallet: %v", err)
	}
	if deposit.HistorySyncStatus != models.DepositHistorySyncStatusCompleted {
		t.Fatalf("history_sync_status = %q, want %q; every consolidation query "+
			"requires 'completed', and on Bitcoin an unswept wallet is an unpayable one",
			deposit.HistorySyncStatus, models.DepositHistorySyncStatusCompleted)
	}

	// The confirmation worker owns this transition for imported and live rows
	// alike; it is applied directly here because this test is about what the
	// UTXO lane does AFTER it, not about confirmation itself.
	confirmImportedTransactions(t, db, networkID)
	drainUTXOLane(t, db, networkID, ingester)

	coins := readCoins(t, db, networkID)
	if len(coins) != 2 {
		t.Fatalf("coins = %+v, want the two pre-cutover deposits; a UTXO chain "+
			"cannot spend a balance, only outpoints", coins)
	}
	consumed, ok := coins["0x"+testHash(1)+":0"]
	if !ok {
		t.Fatalf("coins %+v hold no outpoint for the deposit at height 900", coins)
	}
	if consumed.Status != "spent" || consumed.SpentBy == nil || *consumed.SpentBy != "0x"+testHash(3) {
		t.Fatalf("the pre-cutover deposit is %+v, want spent by %s: this coin was "+
			"taken before the cutover and holding it available offers the signer "+
			"money that no longer exists", consumed, "0x"+testHash(3))
	}
	held, ok := coins["0x"+testHash(2)+":0"]
	if !ok {
		t.Fatalf("coins %+v hold no outpoint for the deposit at height 800", coins)
	}
	if held.Status != "available" || held.AmountSat != 400_000 {
		t.Fatalf("the unspent pre-cutover deposit is %+v, want 400000 sat available", held)
	}
	// Nothing above H. Live scanning has owned that block since activation, and
	// a second writer for it would double-count real money.
	if _, above := coins["0x"+testHash(9)+":0"]; above {
		t.Fatal("a coin above the frozen boundary was imported by history as well " +
			"as scanned live")
	}
}

// TestRestartingTheLaneChangesNothing drives the same wallet's history a second
// time from a fresh worker, which is what a process restart or a redelivered
// page produces.
func TestRestartingTheLaneChangesNothing(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID, assetID := seedBitcoinNetwork(t, db)
	depositWalletID := seedQueuedDepositWallet(t, db, networkID, assetID)
	seedLiveCheckpoint(t, db, networkID)

	page := DiscoveryPage{
		Transactions: []DiscoveredTransaction{
			{TxID: testHash(3), Height: 950, Confirmed: true},
			{TxID: testHash(1), Height: 900, Confirmed: true},
		},
		Exhausted: true,
	}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chainbitcoin.Observation]{
		900: blockWith(900, deposit(900, 1, 700_000)),
		950: blockWith(950, spend(950, 3, 1, 700_000)),
	}}

	enqueuer, err := historybackfill.NewActivationEnqueuer(
		ActivationPlan(networkID, time.Minute, 5))
	if err != nil {
		t.Fatalf("compose the activation plan: %v", err)
	}
	allocations, err := walletallocation.NewSQLStore(db, enqueuer)
	if err != nil {
		t.Fatalf("compose the allocation store: %v", err)
	}
	ctx := context.Background()
	job, err := allocations.Claim(ctx, "restart-test", []uuid.UUID{networkID}, time.Minute)
	if err != nil || job == nil {
		t.Fatalf("claim the queued deposit wallet: %v (job %v)", err, job)
	}
	if err := allocations.Complete(ctx, *job, walletallocation.Allocation{
		WalletID: depositWalletID, Address: walletAddress, ActualAddressType: "bech32",
	}); err != nil {
		t.Fatalf("activate the deposit wallet: %v", err)
	}

	ingester, err := bitcoinutxo.NewIngester(
		db, networkID, &chaincfg.TestNet3Params, bitcoinutxo.IngestConfig{})
	if err != nil {
		t.Fatalf("compose the UTXO ingester: %v", err)
	}
	advanceUTXOCursor(t, db, networkID, 1001)

	run := func() {
		discovery := &stubDiscovery{claimed: 2, tip: 2000, pages: []DiscoveryPage{page}}
		worker := newHistoryWorker(t, db, networkID, discovery, blocks)
		for delivery := 0; delivery < 5; delivery++ {
			processed, runErr := worker.RunOnce(ctx)
			if runErr != nil {
				t.Fatalf("history delivery: %v", runErr)
			}
			if !processed {
				break
			}
		}
		confirmImportedTransactions(t, db, networkID)
		drainUTXOLane(t, db, networkID, ingester)
	}
	run()
	first := readCoins(t, db, networkID)
	deliveredOnce := len(blocks.requested)

	// Re-enqueue the same wallet, exactly as a re-enrollment would, and run the
	// whole lane again.
	if err := db.Exec(`
		UPDATE deposit_wallets
		   SET history_sync_status = 'pending', history_sync_completed_at = NULL
		 WHERE id = ?
	`, depositWalletID).Error; err != nil {
		t.Fatalf("reset the wallet's history state: %v", err)
	}
	if _, err := enqueuer.EnqueueExistingWallets(ctx, db, []uuid.UUID{networkID}, 10); err != nil {
		t.Fatalf("re-enroll the wallet: %v", err)
	}
	run()
	second := readCoins(t, db, networkID)

	// The second run really re-imported. Every claim in this lane is gated on
	// deposit.history_sync_status IN ('pending','running') (repository.go:140),
	// so if the reset above ever silently stopped taking — a renamed column, a
	// status this UPDATE does not produce, a wallet id that matches nothing —
	// run() would claim no job, read no block, and write nothing. first ==
	// second would then hold trivially and every comparison below would pass
	// while proving nothing about re-delivery at all.
	if len(blocks.requested) <= deliveredOnce {
		t.Fatalf("the restarted lane read %d blocks in total against %d after the "+
			"first run (requested %v); it claimed no job, so the unchanged coin set "+
			"below is what running the lane ONCE produces",
			len(blocks.requested), deliveredOnce, blocks.requested)
	}

	if len(first) != len(second) {
		t.Fatalf("coins %d -> %d across a restart, want the set unchanged",
			len(first), len(second))
	}
	for outpoint, coin := range first {
		again, ok := second[outpoint]
		if !ok {
			t.Fatalf("outpoint %s disappeared across the restart", outpoint)
		}
		if coin.Status != again.Status || coin.AmountSat != again.AmountSat {
			t.Fatalf("outpoint %s changed across the restart: %+v -> %+v",
				outpoint, coin, again)
		}
	}
}

// newHistoryWorker composes the lane exactly as the chain module does: the real
// registry, the real SQL store, and Bitcoin's own page writer. Only the address
// index and the node are stubbed, because neither is what these tests are about.
func newHistoryWorker(
	t *testing.T, db *gorm.DB, networkID uuid.UUID,
	discovery Discovery, blocks BlockSource,
) *historybackfill.Worker {
	t.Helper()
	var assetID uuid.UUID
	if err := db.Raw(`
		SELECT id FROM chain_assets WHERE blockchain_id = ? AND standard = 'native'
	`, networkID).Row().Scan(&assetID); err != nil {
		t.Fatalf("load the native asset: %v", err)
	}
	decoder, err := chainbitcoin.NewDecoder(chainbitcoin.Asset{ChainAssetID: assetID})
	if err != nil {
		t.Fatalf("compose a decoder: %v", err)
	}
	adapter, err := NewAdapter(networkID, discovery, blocks, decoder)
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
	pageWriter, err := NewPageWriter(writer)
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

// advanceUTXOCursor puts the monotonic high-water mark where a running
// deployment's would be: past every height the imported history lands at. This
// is the condition that makes the import unreachable without the trailing
// cursor, so a fixture that skipped it would prove nothing.
func advanceUTXOCursor(t *testing.T, db *gorm.DB, networkID uuid.UUID, position int64) {
	t.Helper()
	if err := db.Exec(`
		INSERT INTO bitcoin_utxo_ingestion_cursors (blockchain_id, next_position, replay_position)
		VALUES (?, ?, ?)`, networkID, position, position).Error; err != nil {
		t.Fatalf("advance the UTXO cursor: %v", err)
	}
}

// confirmImportedTransactions stands in for the confirmation worker, which owns
// this transition on every chain. A coin enters the spendable set only from a
// CONFIRMED transaction, which is what stops an address index's say-so from
// minting spendable money.
func confirmImportedTransactions(t *testing.T, db *gorm.DB, networkID uuid.UUID) {
	t.Helper()
	if err := db.Exec(`
		UPDATE chain_events SET status = 'canonical', finality = 'confirmed',
		       updated_at = clock_timestamp()
		 WHERE blockchain_id = ? AND status <> 'orphaned'`, networkID).Error; err != nil {
		t.Fatalf("promote the imported events: %v", err)
	}
	if err := db.Exec(`
		UPDATE chain_transactions
		   SET state = 'confirmed', current_confirmation_count = required_confirmation_count,
		       remaining_confirmation_count = 0, progress_percent = 100,
		       confirmed_at = clock_timestamp(), confirmation_calculated_at = clock_timestamp(),
		       updated_at = clock_timestamp()
		 WHERE blockchain_id = ? AND state IN ('detected', 'confirming')`,
		networkID).Error; err != nil {
		t.Fatalf("confirm the imported transactions: %v", err)
	}
}

func drainUTXOLane(
	t *testing.T, db *gorm.DB, networkID uuid.UUID, ingester *bitcoinutxo.Ingester,
) {
	t.Helper()
	type positions struct {
		Next   int64 `gorm:"column:next_position"`
		Replay int64 `gorm:"column:replay_position"`
	}
	previous := positions{Next: -1, Replay: -1}
	for cycle := 0; cycle < 20; cycle++ {
		if _, err := ingester.RunOnce(context.Background()); err != nil {
			t.Fatalf("UTXO ingest cycle %d: %v", cycle, err)
		}
		var current positions
		if err := db.Raw(`
			SELECT next_position, replay_position FROM bitcoin_utxo_ingestion_cursors
			 WHERE blockchain_id = ?`, networkID).Scan(&current).Error; err != nil {
			t.Fatalf("read the UTXO cursor: %v", err)
		}
		if current == previous {
			return
		}
		previous = current
	}
	t.Fatal("the UTXO lane never settled")
}

type materialisedCoin struct {
	AmountSat int64   `gorm:"column:amount_sat"`
	Status    string  `gorm:"column:status"`
	SpentBy   *string `gorm:"column:spent_by_txid"`
	Outpoint  string  `gorm:"column:outpoint"`
}

func readCoins(t *testing.T, db *gorm.DB, networkID uuid.UUID) map[string]materialisedCoin {
	t.Helper()
	var rows []materialisedCoin
	if err := db.Raw(`
		SELECT amount_sat, status, spent_by_txid, txid || ':' || vout AS outpoint
		  FROM bitcoin_utxos WHERE blockchain_id = ?`, networkID).Scan(&rows).Error; err != nil {
		t.Fatalf("read the coin set: %v", err)
	}
	coins := make(map[string]materialisedCoin, len(rows))
	for _, row := range rows {
		coins[row.Outpoint] = row
	}
	return coins
}

func seedBitcoinNetwork(t *testing.T, db *gorm.DB) (networkID, assetID uuid.UUID) {
	t.Helper()
	now := time.Now().UTC().Add(-time.Second)
	coinID, chainID := uuid.New(), uuid.New()
	networkID, assetID = uuid.New(), uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Coin{
		ID: coinID, Code: "btc-history-" + uuid.NewString(), Name: "History BTC",
		Symbol: "BTC", IsActive: true, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed coin: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.Chain{
		ID: chainID, Code: "bitcoin-history-" + uuid.NewString(), Name: "Bitcoin",
		Symbol: "BTC", NativeCoinID: &coinID, IsActive: true, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed chain: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.Blockchain{
		ID: networkID, ChainID: chainID, Name: "Bitcoin Signet", Symbol: "BTC",
		Network: models.BlockchainNetwork("testnet"), CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed blockchain: %v", err)
	}
	// The manifest names the asset, because the canonical writer refuses an
	// effect whose asset is not in the revision the batch was frozen against —
	// which is exactly the guard that stops a history import from crediting an
	// asset the wallet was never admitted for.
	manifest := `[{"asset_id":"` + assetID.String() + `"}]`
	if err := db.Omit(clause.Associations).Create(&models.AssetAllowlistRevision{
		BlockchainID: networkID, Revision: 1, Manifest: datatypes.JSON([]byte(manifest)),
		AssetCount: 1, ContentHash: "sha256:bitcoin-history-" + networkID.String(),
		CreatedBy: "history-reachability-test", ActivatedAt: now, CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed allowlist revision: %v", err)
	}
	decimals := 8
	if err := db.Omit(clause.Associations).Create(&models.CanonicalAsset{
		ID: assetID, CoinID: coinID, BlockchainID: networkID, AssetKey: "native",
		Standard: models.AssetStandardNative, AmountModel: ledger.AmountModelAtomicInteger,
		Decimals: &decimals, Identity: datatypes.JSON([]byte(`{"kind":"native"}`)),
		RegisteredRevision: 1, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed native asset: %v", err)
	}
	policyID := uuid.New()
	required := int64(1)
	if err := db.Omit(clause.Associations).Create(&models.ConfirmationPolicy{
		ID: policyID, BlockchainID: networkID, Version: 1,
		Mode: models.ConfirmationPolicyModeCount, RequiredConfirmationCount: &required,
		CreatedBy: "history-reachability-test", ChangeReason: "history reachability fixture",
		ActivatedAt: now, CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed confirmation policy: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.ConfirmationPolicyHead{
		BlockchainID: networkID, PolicyID: policyID, PolicyVersion: 1,
		ActivatedBy:      "history-reachability-test",
		ActivationReason: "history reachability fixture",
		ActivatedAt:      now, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed confirmation policy head: %v", err)
	}
	verified := int64(1)
	if err := db.Omit(clause.Associations).Create(&models.ChainAssetState{
		ChainAssetID: assetID, BlockchainID: networkID,
		State: models.ChainAssetStateActive, DepositEnabled: true,
		AllowlistRevision: 1, VerifiedPosition: &verified,
		Verification: datatypes.JSON([]byte(`{"test":true}`)),
	}).Error; err != nil {
		t.Fatalf("seed asset state: %v", err)
	}
	return networkID, assetID
}

func seedQueuedDepositWallet(
	t *testing.T, db *gorm.DB, networkID, assetID uuid.UUID,
) uuid.UUID {
	t.Helper()
	now := time.Now().UTC()
	walletID, metaID := uuid.New(), uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.WalletMeta{
		ID: metaID, MainWallet: treasuryAddress, BlockchainID: networkID,
	}).Error; err != nil {
		t.Fatalf("seed wallet meta: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.Wallet{
		ID: walletID, Address: walletAddress, MetaID: metaID, Index: 1,
		DerivationPath: "m/84'/1'/0'/0/1",
	}).Error; err != nil {
		t.Fatalf("seed wallet: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.DepositWallet{
		ID: walletID, ProjectID: defaultProjectID, BlockchainID: networkID,
		ExternalID:           "bitcoin-history-" + walletID.String(),
		RequestedAddressType: "bech32",
		Status:               models.DepositWalletStatusQueued,
		HistorySyncStatus:    models.DepositHistorySyncStatusPending,
		MaxAttempts:          5, NextAttemptAt: &now,
		RequestedBy: "history-reachability-test", CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed deposit wallet: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.DepositWalletRequestedAsset{
		DepositWalletID: walletID, BlockchainID: networkID,
		ChainAssetID: assetID, AllowlistRevision: 1, CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed requested asset: %v", err)
	}
	return walletID
}

// seedLiveCheckpoint stands in for the canonical scanner. Activation refuses a
// stale, halted or unversioned checkpoint, so the values here are the ones a
// healthy scanner would have written.
func seedLiveCheckpoint(t *testing.T, db *gorm.DB, networkID uuid.UUID) {
	t.Helper()
	now := time.Now().UTC()
	hash := "0x" + testHash(9)
	position := int64(1000)
	lag := int64(0)
	if err := db.Omit(clause.Associations).Create(&models.ChainSyncCheckpoint{
		ID: uuid.New(), BlockchainID: networkID, Stream: bitcoinlive.Stream,
		NextPosition: position + 1, LastBlockHash: &hash, AllowlistRevision: 1,
		Version: 1, ObservedPosition: &position, ObservedHash: &hash,
		NodeHeadsObservedAt: &now, LastSuccessfulScanAt: &now,
		ScannerStale: false, ScannerLag: &lag,
	}).Error; err != nil {
		t.Fatalf("seed live checkpoint: %v", err)
	}
}
