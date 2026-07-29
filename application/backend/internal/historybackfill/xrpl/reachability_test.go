package xrpl

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/chainsync/scan"
	chainxrpl "fiatless/internal/chainsync/xrpl"
	xrpllive "fiatless/internal/chainsync/xrpl/live"
	"fiatless/internal/historybackfill"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
	"fiatless/internal/walletallocation"
)

// defaultProjectID is seeded by migration 6.
var defaultProjectID = uuid.MustParse("00000000-0000-0000-0000-000000000001")

// TestAllocatingADepositWalletCompletesItsHistory is the end-to-end reachability
// proof, and it exists because every part of this lane fails SILENTLY.
//
// A wallet whose history job is never enqueued, or is enqueued under a
// (provider, stream) no adapter serves, or is claimed by a worker whose registry
// does not hold it, ends in exactly one observable state: deposit_wallets.
// history_sync_status stays 'pending' forever. Nothing errors, no task looks
// unhealthy, and every sweep query in internal/evmsweep quietly skips the
// wallet. Inspection cannot tell that apart from a wallet with no history, so
// the whole chain from allocation to 'completed' is driven here for real.
func TestAllocatingADepositWalletCompletesItsHistory(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID, assetID := seedXRPLNetwork(t, db)
	depositWalletID := seedQueuedDepositWallet(t, db, networkID, assetID)
	seedLiveCheckpoint(t, db, networkID)

	enqueuer, err := historybackfill.NewActivationEnqueuer(
		ActivationPlan(networkID, time.Minute, 5))
	if err != nil {
		t.Fatalf("compose the XRPL history activation plan: %v", err)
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
		WalletID: depositWalletID, Address: walletAddress, ActualAddressType: "xrpl_classic",
	}); err != nil {
		t.Fatalf("activate the deposit wallet: %v", err)
	}

	var enqueued []models.HistoryBackfillJob
	if err := db.Where("deposit_wallet_id = ?", depositWalletID).Find(&enqueued).Error; err != nil {
		t.Fatalf("read the enqueued history jobs: %v", err)
	}
	if len(enqueued) != 1 {
		t.Fatalf("history jobs = %d, want exactly one XRPL stream", len(enqueued))
	}
	if enqueued[0].Provider != ProviderRippled || enqueued[0].Stream != StreamHistory {
		t.Fatalf("enqueued %s/%s, want this adapter's %s/%s",
			enqueued[0].Provider, enqueued[0].Stream, ProviderRippled, StreamHistory)
	}

	// The wallet has no history at all, so one delivery drains the range and
	// terminates. That is the case worth proving: it is the one where "did
	// nothing" and "is broken" look identical from the outside.
	worker := newHistoryWorker(t, db, networkID)
	processed, err := worker.RunOnce(ctx)
	if err != nil {
		t.Fatalf("run the history worker: %v", err)
	}
	if !processed {
		t.Fatal("the history worker claimed nothing; the enqueued job is unreachable " +
			"from the registry and the wallet would stay 'pending' forever")
	}

	var deposit models.DepositWallet
	if err := db.First(&deposit, "id = ?", depositWalletID).Error; err != nil {
		t.Fatalf("read the deposit wallet: %v", err)
	}
	if deposit.HistorySyncStatus != models.DepositHistorySyncStatusCompleted {
		t.Fatalf("history_sync_status = %q, want %q; every sweep query requires 'completed'",
			deposit.HistorySyncStatus, models.DepositHistorySyncStatusCompleted)
	}
}

// newHistoryWorker composes the lane exactly as a chain module does: the real
// registry, the real SQL store. Only the node is stubbed, because a node is not
// what this test is about.
func newHistoryWorker(t *testing.T, db *gorm.DB, networkID uuid.UUID) *historybackfill.Worker {
	t.Helper()
	decoder, err := chainxrpl.NewDecoder(chainxrpl.Asset{ChainAssetID: uuid.New()})
	if err != nil {
		t.Fatalf("compose a decoder: %v", err)
	}
	adapter, err := NewAdapter(networkID, &stubDiscovery{},
		&stubLedgers{ledgers: map[uint64]scan.BlockEnvelope[chainxrpl.Observation]{}},
		decoder, Config{FloorLedger: testFloorLedger})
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

func seedXRPLNetwork(t *testing.T, db *gorm.DB) (networkID, assetID uuid.UUID) {
	t.Helper()
	now := time.Now().UTC().Add(-time.Second)
	coinID, chainID := uuid.New(), uuid.New()
	networkID, assetID = uuid.New(), uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Coin{
		ID: coinID, Code: "xrp-history-" + uuid.NewString(), Name: "History XRP",
		Symbol: "XRP", IsActive: true, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed coin: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.Chain{
		ID: chainID, Code: "xrpl-history-" + uuid.NewString(), Name: "XRPL",
		Symbol: "XRP", NativeCoinID: &coinID, IsActive: true, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed chain: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.Blockchain{
		ID: networkID, ChainID: chainID, Name: "XRPL Testnet", Symbol: "XRP",
		Network: models.BlockchainNetwork(models.XRPLTestnet), CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed blockchain: %v", err)
	}
	// The manifest MUST list the asset. The canonical writer refuses an effect
	// whose asset is absent from the revision, and a revision is immutable once
	// written, so an empty one cannot be repaired later — it quietly limits every
	// test in this package to batches that move no money.
	//
	// It was empty until the convergence test tried to credit a Payment and was
	// refused. Nothing noticed before that, because the only test here asserts a
	// wallet with NO history reaching 'completed', which needs no credited
	// effect at all.
	if err := db.Omit(clause.Associations).Create(&models.AssetAllowlistRevision{
		BlockchainID: networkID, Revision: 1,
		Manifest:   datatypes.JSON([]byte(`[{"asset_id":"` + assetID.String() + `"}]`)),
		AssetCount: 1, ContentHash: "sha256:xrpl-history-" + networkID.String(),
		CreatedBy: "history-reachability-test", ActivatedAt: now, CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed allowlist revision: %v", err)
	}
	decimals := 6
	if err := db.Omit(clause.Associations).Create(&models.CanonicalAsset{
		ID: assetID, CoinID: coinID, BlockchainID: networkID, AssetKey: "native",
		Standard: models.AssetStandardNative, AmountModel: ledger.AmountModelAtomicInteger,
		Decimals: &decimals, Identity: datatypes.JSON([]byte(`{"kind":"native"}`)),
		RegisteredRevision: 1, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed native asset: %v", err)
	}
	// The canonical writer refuses every batch, including an empty one, on a
	// network with no active confirmation policy.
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
		ID: metaID, MainWallet: otherAddress, BlockchainID: networkID,
	}).Error; err != nil {
		t.Fatalf("seed wallet meta: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.Wallet{
		ID: walletID, Address: walletAddress, MetaID: metaID, Index: 1,
		DerivationPath: "m/44'/144'/0'/0/1",
	}).Error; err != nil {
		t.Fatalf("seed wallet: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.DepositWallet{
		ID: walletID, ProjectID: defaultProjectID, BlockchainID: networkID,
		ExternalID:           "xrpl-history-" + walletID.String(),
		RequestedAddressType: "xrpl_classic",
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
	hash := "0x" + strings.ToLower(testHash(9))
	position := int64(1000)
	lag := int64(0)
	if err := db.Omit(clause.Associations).Create(&models.ChainSyncCheckpoint{
		ID: uuid.New(), BlockchainID: networkID, Stream: xrpllive.Stream,
		NextPosition: position + 1, LastBlockHash: &hash, AllowlistRevision: 1,
		Version: 1, ObservedPosition: &position, ObservedHash: &hash,
		NodeHeadsObservedAt: &now, LastSuccessfulScanAt: &now,
		ScannerStale: false, ScannerLag: &lag,
	}).Error; err != nil {
		t.Fatalf("seed live checkpoint: %v", err)
	}
}
