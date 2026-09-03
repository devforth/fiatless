package tron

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
	chaintron "fiatless/internal/chainsync/tron"
	tronlive "fiatless/internal/chainsync/tron/live"
	"fiatless/internal/historybackfill"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
	"fiatless/internal/walletallocation"
)

// tronProjectID is the default project migration 8 seeds. Inventing one here
// would only trip deposit_wallets_project_id_fkey.
var tronProjectID = uuid.MustParse("00000000-0000-0000-0000-000000000001")

type tronCanonicalCounts struct {
	transactions int64
	events       int64
	effects      int64
	credited     float64
}

// TestLiveAndHistoryImportTheSameTronBlockExactlyOnce is the convergence
// property Tron had no test for at all (R1).
//
// Both the adapter and the goal document previously rested on prose: history
// imports whole BLOCKS from the node and decodes them with the same decoder the
// live scanner uses, so the two lanes are said to agree "by construction". That
// is a claim about the code, not evidence about the database, and the failure it
// would hide is the worst kind — a second effect for one on-chain movement
// doubles the wallet's credited balance, and both rows are individually well
// formed so nothing looks wrong.
//
// The overlap is not hypothetical. A resumed wallet freezes a NEW boundary at
// today's checkpoint, so the range live scanning already covered is walked a
// second time. Here the same block is written by BOTH lanes and the assertion is
// on counts and on the summed amount: one transaction, one event, one effect,
// one credit.
func TestLiveAndHistoryImportTheSameTronBlockExactlyOnce(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID, assetID := seedTronNetwork(t, db)
	depositWalletID := seedQueuedTronWallet(t, db, networkID, assetID)
	seedTronLiveCheckpoint(t, db, networkID)
	ctx := context.Background()

	// Ownership links must exist BEFORE any effect is written, or the credit is
	// dropped and this test would pass while proving nothing.
	activateTronWallet(t, db, networkID, depositWalletID)

	const blockPosition = 900
	blockHash := "0x" + repeat("11", 32)
	observation := transferObservation(otherAddress, walletAddress, "5000000")
	eventTime := time.Now().UTC().Add(-time.Hour)

	decoder, err := chaintron.NewDecoder(
		chaintron.Asset{ChainAssetID: assetID, Decimals: 6}, nil)
	if err != nil {
		t.Fatalf("compose a decoder: %v", err)
	}
	decoded, err := decoder.Decode(observation)
	if err != nil {
		t.Fatalf("decode the observation: %v", err)
	}

	// ── The live lane writes it first ───────────────────────────────────────
	writer, err := canonical.NewWriter(
		db, canonical.WithAddressMode(networkID, canonical.AddressExact))
	if err != nil {
		t.Fatalf("compose the canonical writer: %v", err)
	}
	shape, err := scan.CanonicalTransaction(
		decoded, nil, &eventTime, "tron-node:block:"+blockHash)
	if err != nil {
		t.Fatalf("build the live transaction shape: %v", err)
	}
	blockID := seedTronCanonicalBlock(
		t, db, networkID, shape.Block.Position, shape.Block.Hash, eventTime)
	liveTransaction, err := scan.CanonicalTransaction(
		decoded, &blockID, &eventTime, "tron-node:block:"+blockHash)
	if err != nil {
		t.Fatalf("build the live transaction: %v", err)
	}
	if _, err := writer.Write(ctx, canonical.Batch{
		BlockchainID: networkID, AllowlistRevision: 1,
		Source: models.ChainEventSourceNode, Provider: "tron-node",
		Status: models.ChainEventStatusObserved, Finality: models.ChainFinalityProvisional,
		ObservedAt: time.Now().UTC(), Transactions: []canonical.Transaction{liveTransaction},
	}); err != nil {
		t.Fatalf("write the live batch: %v", err)
	}

	live := countTronCanonicalRows(t, db, networkID)
	if live.transactions != 1 || live.effects == 0 || live.credited != 5.0 {
		t.Fatalf("the live write produced %+v; the fixture is not a real 5 TRX "+
			"deposit, so any convergence conclusion from it would be vacuous", live)
	}

	// ── History walks the SAME block, through the real adapter and store ────
	discovery := &stubDiscovery{trx: map[int][]int64{0: {blockPosition}}}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chaintron.Observation]{
		blockPosition: {
			Position: blockPosition, Hash: blockHash, BlockTime: eventTime,
			Observations: []chaintron.Observation{observation},
		},
	}}
	worker := newTronConvergenceWorker(t, db, networkID, assetID, discovery, blocks)
	for cycle := 0; cycle < 4; cycle++ {
		if _, err := worker.RunOnce(ctx); err != nil {
			t.Fatalf("history cycle %d: %v", cycle, err)
		}
	}

	// Two separate things have to be true before the count comparison means
	// anything, and the first one is NOT sufficient on its own.
	//
	// A FETCH is not an IMPORT. adapter.go calls blocks.Block — which is what
	// appends to blocks.requested — BEFORE the per-observation address filter,
	// so `requested` is satisfied by a block that was read and then discarded.
	// A history lane that imported zero transactions passes the re-read check,
	// completes the job, and leaves the counts untouched, so all three of the
	// original guards went green while the dedupe seam was never reached. The
	// test then proved "at most once" and could not distinguish that from
	// NEVER — the silent-import failure adapter.go's own comment warns about,
	// and a wallet that completes with an empty import reads as synchronized to
	// every sweep query.
	var refetched bool
	for _, position := range blocks.requested {
		if position == blockPosition {
			refetched = true
		}
	}
	if !refetched {
		t.Fatalf("history never re-read block %d (requested %v), so this proves "+
			"nothing about convergence", blockPosition, blocks.requested)
	}
	// The load-bearing proof, and NOT a count of indexer events: when dedupe
	// works, history's batch is RECOGNISED as the same event and inserts no new
	// chain_events row, so "an indexer event exists" would fail exactly when
	// convergence succeeds.
	//
	// chain_event_observations is where each SOURCE's sighting is recorded
	// against the one event. Two observations with DIFFERENT sources on a single
	// event is simultaneously proof that history actually presented the
	// transaction and proof that the two lanes collapsed onto one event — which
	// is the whole property. This is the assertion
	// internal/repositories/canonical_evm_convergence_test.go already uses.
	var observations []models.ChainEventObservation
	if err := db.Where("blockchain_id = ?", networkID).
		Order("source").Find(&observations).Error; err != nil {
		t.Fatalf("read chain event observations: %v", err)
	}
	sources := map[models.ChainEventSource]int{}
	events := map[string]struct{}{}
	for _, observation := range observations {
		sources[observation.Source]++
		events[observation.ChainEventID.String()] = struct{}{}
	}
	if sources[models.ChainEventSourceIndexer] == 0 {
		t.Fatalf("history recorded no indexer observation (sources=%v), so it "+
			"imported nothing and the unchanged counts below prove nothing about "+
			"importing the overlap exactly once", sources)
	}
	if sources[models.ChainEventSourceNode] == 0 {
		t.Fatalf("no node observation survived (sources=%v), so the live half is "+
			"not what history converged onto", sources)
	}

	var deposit models.DepositWallet
	if err := db.First(&deposit, "id = ?", depositWalletID).Error; err != nil {
		t.Fatalf("read the deposit wallet: %v", err)
	}
	if deposit.HistorySyncStatus != models.DepositHistorySyncStatusCompleted {
		t.Fatalf("history_sync_status = %q, want completed — the history lane did "+
			"not finish, so the overlap was never actually re-imported",
			deposit.HistorySyncStatus)
	}

	after := countTronCanonicalRows(t, db, networkID)
	if after != live {
		t.Fatalf("re-importing the overlap changed the canonical rows: %+v -> %+v; "+
			"a second effect for one on-chain movement doubles the wallet's balance",
			live, after)
	}
}

func seedTronNetwork(t *testing.T, db *gorm.DB) (networkID, assetID uuid.UUID) {
	t.Helper()
	now := time.Now().UTC().Add(-time.Second)
	coinID, chainID := uuid.New(), uuid.New()
	networkID, assetID = uuid.New(), uuid.New()
	mustSeed(t, db, &models.Coin{
		ID: coinID, Code: "trx-history-" + uuid.NewString(), Name: "History TRX",
		Symbol: "TRX", IsActive: true, CreatedAt: now, UpdatedAt: now,
	})
	mustSeed(t, db, &models.Chain{
		ID: chainID, Code: "tron-history-" + uuid.NewString(), Name: "Tron",
		Symbol: "TRX", NativeCoinID: &coinID, IsActive: true, CreatedAt: now, UpdatedAt: now,
	})
	mustSeed(t, db, &models.Blockchain{
		ID: networkID, ChainID: chainID, Name: "Tron Nile", Symbol: "TRX",
		Network: models.BlockchainNetwork(models.TronTestnetNile), CreatedAt: now, UpdatedAt: now,
	})
	// The manifest must list the asset: the canonical writer refuses an effect
	// whose asset is absent from the revision, and a revision is immutable once
	// written, so an empty one silently limits every batch to moving no money.
	mustSeed(t, db, &models.AssetAllowlistRevision{
		BlockchainID: networkID, Revision: 1,
		Manifest:   datatypes.JSON([]byte(`[{"asset_id":"` + assetID.String() + `"}]`)),
		AssetCount: 1, ContentHash: "sha256:tron-history-" + networkID.String(),
		CreatedBy: "tron-convergence-test", ActivatedAt: now, CreatedAt: now,
	})
	decimals := 6
	mustSeed(t, db, &models.CanonicalAsset{
		ID: assetID, CoinID: coinID, BlockchainID: networkID, AssetKey: "native",
		Standard: models.AssetStandardNative, AmountModel: ledger.AmountModelAtomicInteger,
		Decimals: &decimals, Identity: datatypes.JSON([]byte(`{"kind":"native"}`)),
		RegisteredRevision: 1, CreatedAt: now, UpdatedAt: now,
	})
	// The writer refuses every batch, empty ones included, on a network with no
	// active confirmation policy.
	policyID := uuid.New()
	required := int64(1)
	mustSeed(t, db, &models.ConfirmationPolicy{
		ID: policyID, BlockchainID: networkID, Version: 1,
		Mode: models.ConfirmationPolicyModeCount, RequiredConfirmationCount: &required,
		CreatedBy: "tron-convergence-test", ChangeReason: "tron convergence fixture",
		ActivatedAt: now, CreatedAt: now,
	})
	mustSeed(t, db, &models.ConfirmationPolicyHead{
		BlockchainID: networkID, PolicyID: policyID, PolicyVersion: 1,
		ActivatedBy: "tron-convergence-test", ActivationReason: "tron convergence fixture",
		ActivatedAt: now, CreatedAt: now, UpdatedAt: now,
	})
	verified := int64(1)
	mustSeed(t, db, &models.ChainAssetState{
		ChainAssetID: assetID, BlockchainID: networkID,
		State: models.ChainAssetStateActive, DepositEnabled: true,
		AllowlistRevision: 1, VerifiedPosition: &verified,
		Verification: datatypes.JSON([]byte(`{"test":true}`)),
	})
	return networkID, assetID
}

func seedQueuedTronWallet(
	t *testing.T, db *gorm.DB, networkID, assetID uuid.UUID,
) uuid.UUID {
	t.Helper()
	now := time.Now().UTC()
	walletID, metaID := uuid.New(), uuid.New()
	mustSeed(t, db, &models.WalletMeta{
		ID: metaID, MainWallet: otherAddress, BlockchainID: networkID,
	})
	mustSeed(t, db, &models.Wallet{
		ID: walletID, Address: walletAddress, MetaID: metaID, Index: 1,
		DerivationPath: "m/44'/195'/0'/0/1",
	})
	mustSeed(t, db, &models.DepositWallet{
		ID: walletID, ProjectID: tronProjectID, BlockchainID: networkID,
		ExternalID:           "tron-history-" + walletID.String(),
		RequestedAddressType: "tron_base58",
		Status:               models.DepositWalletStatusQueued,
		HistorySyncStatus:    models.DepositHistorySyncStatusPending,
		MaxAttempts:          5, NextAttemptAt: &now,
		RequestedBy: "tron-convergence-test", CreatedAt: now, UpdatedAt: now,
	})
	mustSeed(t, db, &models.DepositWalletRequestedAsset{
		DepositWalletID: walletID, BlockchainID: networkID,
		ChainAssetID: assetID, AllowlistRevision: 1, CreatedAt: now,
	})
	return walletID
}

// seedTronLiveCheckpoint stands in for the canonical scanner. Activation refuses
// a stale, halted or unversioned checkpoint, so these are the values a healthy
// scanner would have written — and the position puts block 900 safely below H.
func seedTronLiveCheckpoint(t *testing.T, db *gorm.DB, networkID uuid.UUID) {
	t.Helper()
	now := time.Now().UTC()
	hash := "0x" + repeat("ab", 32)
	position := int64(1000)
	lag := int64(0)
	mustSeed(t, db, &models.ChainSyncCheckpoint{
		ID: uuid.New(), BlockchainID: networkID, Stream: tronlive.Stream,
		NextPosition: position + 1, LastBlockHash: &hash, AllowlistRevision: 1,
		Version: 1, ObservedPosition: &position, ObservedHash: &hash,
		NodeHeadsObservedAt: &now, LastSuccessfulScanAt: &now,
		ScannerStale: false, ScannerLag: &lag,
	})
}

// activateTronWallet runs the real allocation path, which is what creates the
// ownership link an effect is credited through and what enqueues the history
// job at a frozen boundary.
func activateTronWallet(
	t *testing.T, db *gorm.DB, networkID, depositWalletID uuid.UUID,
) {
	t.Helper()
	enqueuer, err := historybackfill.NewActivationEnqueuer(
		ActivationPlan(networkID, time.Minute, 5))
	if err != nil {
		t.Fatalf("compose the activation plan: %v", err)
	}
	allocations, err := walletallocation.NewSQLStore(db, enqueuer)
	if err != nil {
		t.Fatalf("compose the allocation store: %v", err)
	}
	job, err := allocations.Claim(
		context.Background(), "tron-convergence-test", []uuid.UUID{networkID}, time.Minute)
	if err != nil || job == nil {
		t.Fatalf("claim the queued deposit wallet: %v (job %v)", err, job)
	}
	if err := allocations.Complete(context.Background(), *job, walletallocation.Allocation{
		WalletID: depositWalletID, Address: walletAddress, ActualAddressType: "tron_base58",
	}); err != nil {
		t.Fatalf("activate the deposit wallet: %v", err)
	}
}

func newTronConvergenceWorker(
	t *testing.T, db *gorm.DB, networkID, assetID uuid.UUID,
	discovery Discovery, blocks BlockSource,
) *historybackfill.Worker {
	t.Helper()
	loader, err := NewSQLAssetLoader(db)
	if err != nil {
		t.Fatalf("compose the asset loader: %v", err)
	}
	return newTronWorker(t, db, networkID, assetID, discovery, blocks, loader,
		historybackfill.DefaultConfig())
}

func newTronWorker(
	t *testing.T, db *gorm.DB, networkID, assetID uuid.UUID,
	discovery Discovery, blocks BlockSource, loader AssetLoader,
	config historybackfill.Config,
) *historybackfill.Worker {
	t.Helper()
	decoder, err := chaintron.NewDecoder(
		chaintron.Asset{ChainAssetID: assetID, Decimals: 6}, nil)
	if err != nil {
		t.Fatalf("compose a decoder: %v", err)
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
	worker, err := historybackfill.NewWorker(store, registry, config)
	if err != nil {
		t.Fatalf("compose the history worker: %v", err)
	}
	return worker
}

// seedTronCanonicalBlock stands in for the live scanner's block write. A NODE
// batch must cite an authoritative block row; an indexer batch must not, and
// that asymmetry is what makes this overlap meaningful rather than a replay of
// one lane twice.
func seedTronCanonicalBlock(
	t *testing.T, db *gorm.DB, networkID uuid.UUID,
	position int64, hash string, blockTime time.Time,
) uuid.UUID {
	t.Helper()
	id := uuid.New()
	blockHash, when := hash, blockTime
	mustSeed(t, db, &models.ChainBlock{
		ID: id, BlockchainID: networkID, Position: position,
		BlockHash: &blockHash, BlockTime: &when,
		Status: models.ChainBlockStatusCanonical, Finality: models.ChainFinalityProvisional,
		Metadata: datatypes.JSON([]byte(`{}`)),
	})
	return id
}

func countTronCanonicalRows(
	t *testing.T, db *gorm.DB, networkID uuid.UUID,
) tronCanonicalCounts {
	t.Helper()
	var counts tronCanonicalCounts
	for query, target := range map[string]*int64{
		"SELECT COUNT(*) FROM chain_transactions WHERE blockchain_id = ?": &counts.transactions,
		"SELECT COUNT(*) FROM chain_events WHERE blockchain_id = ?":       &counts.events,
		"SELECT COUNT(*) FROM chain_effects WHERE blockchain_id = ?":      &counts.effects,
	} {
		if err := db.Raw(query, networkID).Scan(target).Error; err != nil {
			t.Fatalf("count canonical rows: %v", err)
		}
	}
	// The summed amount, not just the row count: two effects that each carry half
	// the value would keep the count honest and the balance wrong.
	if err := db.Raw(`
		SELECT COALESCE(SUM(amount), 0)::float8
		FROM chain_effects WHERE blockchain_id = ? AND address = ?
	`, networkID, walletAddress).Scan(&counts.credited).Error; err != nil {
		t.Fatalf("sum the wallet credit: %v", err)
	}
	return counts
}

func mustSeed(t *testing.T, db *gorm.DB, record any) {
	t.Helper()
	if err := db.Omit(clause.Associations).Create(record).Error; err != nil {
		t.Fatalf("seed %T: %v", record, err)
	}
}
