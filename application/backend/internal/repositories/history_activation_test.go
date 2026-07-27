package repositories_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"fiatless/internal/historybackfill"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
	"fiatless/internal/walletallocation"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type historyActivationFixture struct {
	db           *gorm.DB
	projectID    uuid.UUID
	blockchainID uuid.UUID
	assetID      uuid.UUID
	walletID     uuid.UUID
	address      string
	checkpointID uuid.UUID
}

func newHistoryActivationFixture(t *testing.T) historyActivationFixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	decimals := 18
	asset := seedExternalAssetFixture(t, db, "ethereum", &decimals, ledger.AmountModelAtomicInteger)
	walletID := uuid.New()
	metaID := uuid.New()
	address := "0x" + strings.Repeat("44", 20)
	if err := db.Omit(clause.Associations).Create(&models.WalletMeta{
		ID: metaID, MainWallet: "0x" + strings.Repeat("33", 20), BlockchainID: asset.NetworkID,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Omit(clause.Associations).Create(&models.Wallet{
		ID: walletID, Address: address, MetaID: metaID, Index: 1,
		DerivationPath: "m/44'/60'/0'/0/1",
	}).Error; err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := db.Omit(clause.Associations).Create(&models.DepositWallet{
		ID: walletID, ProjectID: defaultExternalProjectID, BlockchainID: asset.NetworkID,
		ExternalID: "history-activation-" + walletID.String(), RequestedAddressType: "evm_hex",
		Status:            models.DepositWalletStatusQueued,
		HistorySyncStatus: models.DepositHistorySyncStatusPending,
		MaxAttempts:       5, NextAttemptAt: &now, RequestedBy: "history-activation-test",
		CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Omit(clause.Associations).Create(&models.DepositWalletRequestedAsset{
		DepositWalletID: walletID, BlockchainID: asset.NetworkID,
		ChainAssetID: asset.AssetID, AllowlistRevision: 1, CreatedAt: now,
	}).Error; err != nil {
		t.Fatal(err)
	}
	hash := "0xblock100"
	position := int64(100)
	checkpointID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.ChainSyncCheckpoint{
		ID: checkpointID, BlockchainID: asset.NetworkID,
		Stream: "live:evm:canonical:v1", NextPosition: 101,
		LastBlockHash: &hash, AllowlistRevision: 1,
		ObservedPosition: &position, ObservedHash: &hash,
		NodeHeadsObservedAt: &now, LastSuccessfulScanAt: &now,
		ScannerStale: false, ScannerLag: int64Ptr(0),
	}).Error; err != nil {
		t.Fatal(err)
	}
	return historyActivationFixture{
		db: db, projectID: defaultExternalProjectID, blockchainID: asset.NetworkID,
		assetID: asset.AssetID, walletID: walletID, address: address, checkpointID: checkpointID,
	}
}

func (f historyActivationFixture) allocationStore(t *testing.T) *walletallocation.SQLStore {
	t.Helper()
	enqueuer, err := historybackfill.NewActivationEnqueuer(
		historybackfill.EVMActivationPlan(f.blockchainID, time.Minute, 4),
	)
	if err != nil {
		t.Fatalf("construct history activation enqueuer: %v", err)
	}
	store, err := walletallocation.NewSQLStore(f.db, enqueuer)
	if err != nil {
		t.Fatalf("construct allocation store with history hook: %v", err)
	}
	return store
}

func (f historyActivationFixture) claim(t *testing.T, store *walletallocation.SQLStore, owner string) *walletallocation.Job {
	t.Helper()
	job, err := store.Claim(context.Background(), owner, []uuid.UUID{f.blockchainID}, time.Minute)
	if err != nil {
		t.Fatalf("claim deposit allocation: %v", err)
	}
	return job
}

func (f historyActivationFixture) allocation() walletallocation.Allocation {
	return walletallocation.Allocation{
		WalletID: f.walletID, Address: f.address, ActualAddressType: "evm_hex",
	}
}

func TestWalletActivationAtomicallyFreezesHistoryBoundaryAndEnqueuesStreams(t *testing.T) {
	fixture := newHistoryActivationFixture(t)
	store := fixture.allocationStore(t)
	job := fixture.claim(t, store, "activation-enqueuer")
	if err := store.Complete(context.Background(), *job, fixture.allocation()); err != nil {
		t.Fatalf("complete allocation with history enqueue: %v", err)
	}

	var deposit models.DepositWallet
	if err := fixture.db.First(&deposit, "id = ?", fixture.walletID).Error; err != nil {
		t.Fatal(err)
	}
	if deposit.Status != models.DepositWalletStatusActive ||
		deposit.HistorySyncStatus != models.DepositHistorySyncStatusPending {
		t.Fatalf("activated deposit = %#v", deposit)
	}
	var jobs []models.HistoryBackfillJob
	if err := fixture.db.Where("deposit_wallet_id = ?", fixture.walletID).
		Order("stream").Find(&jobs).Error; err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 || jobs[0].Stream != "evm_txlist" {
		t.Fatalf("native EVM history jobs = %#v", jobs)
	}
	for _, historyJob := range jobs {
		if historyJob.JobProtocol != models.HistoryBackfillJobProtocolCanonical ||
			historyJob.DepositWalletID == nil || *historyJob.DepositWalletID != fixture.walletID ||
			historyJob.BoundaryCapturedAt == nil {
			t.Fatalf("history job identity = %#v", historyJob)
		}
		var boundary struct {
			Position          int64     `json:"position"`
			BlockHash         string    `json:"block_hash"`
			CheckpointID      uuid.UUID `json:"checkpoint_id"`
			CheckpointVersion int64     `json:"checkpoint_version"`
		}
		if err := json.Unmarshal(historyJob.FrozenUpperBoundary, &boundary); err != nil {
			t.Fatal(err)
		}
		if boundary.Position != 100 || boundary.BlockHash != "0xblock100" ||
			boundary.CheckpointID != fixture.checkpointID || boundary.CheckpointVersion != 0 {
			t.Fatalf("frozen boundary = %#v", boundary)
		}
	}
	var snapshots int64
	if err := fixture.db.Model(&models.HistoryBackfillJobAsset{}).
		Where("deposit_wallet_id = ? AND chain_asset_id = ?", fixture.walletID, fixture.assetID).
		Count(&snapshots).Error; err != nil {
		t.Fatal(err)
	}
	if snapshots != 1 {
		t.Fatalf("history asset snapshot count = %d, want 1", snapshots)
	}
	var queuedEvents int64
	if err := fixture.db.Model(&models.OutboxEvent{}).
		Where("aggregate_id = ? AND event_type = 'wallet.history_sync.queued'", fixture.walletID.String()).
		Count(&queuedEvents).Error; err != nil {
		t.Fatal(err)
	}
	if queuedEvents != 1 {
		t.Fatalf("history queued outbox count = %d, want 1", queuedEvents)
	}
}

func TestWalletActivationRollsBackWhenLiveCheckpointIsUnavailable(t *testing.T) {
	fixture := newHistoryActivationFixture(t)
	if err := fixture.db.Delete(&models.ChainSyncCheckpoint{}, "id = ?", fixture.checkpointID).Error; err != nil {
		t.Fatal(err)
	}
	store := fixture.allocationStore(t)
	job := fixture.claim(t, store, "activation-no-checkpoint")
	err := store.Complete(context.Background(), *job, fixture.allocation())
	if err == nil || !strings.Contains(err.Error(), "history_checkpoint_unavailable") {
		t.Fatalf("completion error = %v", err)
	}

	var deposit models.DepositWallet
	if err := fixture.db.First(&deposit, "id = ?", fixture.walletID).Error; err != nil {
		t.Fatal(err)
	}
	if deposit.Status != models.DepositWalletStatusAllocating || deposit.WalletID != nil || deposit.Address != nil {
		t.Fatalf("wallet activation escaped failed history transaction: %#v", deposit)
	}
	var jobs int64
	if err := fixture.db.Model(&models.HistoryBackfillJob{}).Count(&jobs).Error; err != nil {
		t.Fatal(err)
	}
	if jobs != 0 {
		t.Fatalf("history jobs escaped failed activation: %d", jobs)
	}
}

func TestWalletActivationCheckpointRaceProducesExactHAndHPlusOneHandoff(t *testing.T) {
	fixture := newHistoryActivationFixture(t)
	store := fixture.allocationStore(t)
	job := fixture.claim(t, store, "activation-race")

	scannerTx := fixture.db.Begin()
	if scannerTx.Error != nil {
		t.Fatal(scannerTx.Error)
	}
	defer scannerTx.Rollback()
	var locked struct {
		ID uuid.UUID `gorm:"column:id"`
	}
	if err := scannerTx.Raw(`
		SELECT id FROM chain_sync_checkpoints WHERE id = ? FOR UPDATE
	`, fixture.checkpointID).Scan(&locked).Error; err != nil || locked.ID != fixture.checkpointID {
		t.Fatalf("lock scanner checkpoint: id=%s err=%v", locked.ID, err)
	}

	completion := make(chan error, 1)
	go func() {
		completion <- store.Complete(context.Background(), *job, fixture.allocation())
	}()
	select {
	case err := <-completion:
		t.Fatalf("activation bypassed checkpoint lock: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	var visible int64
	if err := scannerTx.Model(&models.DepositWallet{}).
		Where("id = ? AND status = 'active'", fixture.walletID).Count(&visible).Error; err != nil {
		t.Fatal(err)
	}
	if visible != 0 {
		t.Fatal("scanner transaction observed wallet before activation/handoff commit")
	}
	if err := scannerTx.Exec(`
		UPDATE chain_sync_checkpoints
		SET next_position = 102, last_block_hash = '0xblock101', version = version + 1,
			observed_position = 101, observed_hash = '0xblock101',
			node_heads_observed_at = clock_timestamp(),
			last_successful_scan_at = clock_timestamp(), scanner_stale = false,
			scanner_lag = 0, updated_at = clock_timestamp()
		WHERE id = ?
	`, fixture.checkpointID).Error; err != nil {
		t.Fatal(err)
	}
	if err := scannerTx.Commit().Error; err != nil {
		t.Fatal(err)
	}
	if err := <-completion; err != nil {
		t.Fatalf("complete activation after scanner commit: %v", err)
	}

	var jobs []models.HistoryBackfillJob
	if err := fixture.db.Where("deposit_wallet_id = ?", fixture.walletID).Find(&jobs).Error; err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 {
		t.Fatalf("history jobs = %d, want 1", len(jobs))
	}
	for _, historyJob := range jobs {
		var boundary struct {
			Position int64 `json:"position"`
		}
		if err := json.Unmarshal(historyJob.FrozenUpperBoundary, &boundary); err != nil {
			t.Fatal(err)
		}
		if boundary.Position != 101 {
			t.Fatalf("history boundary = %d, want scanner-committed H=101", boundary.Position)
		}
	}
	// The next scanner claim starts from checkpoint.next_position=102 and the
	// just-committed wallet is now active, proving the other half of H/H+1.
	var checkpoint models.ChainSyncCheckpoint
	if err := fixture.db.First(&checkpoint, "id = ?", fixture.checkpointID).Error; err != nil {
		t.Fatal(err)
	}
	var active int64
	if err := fixture.db.Model(&models.DepositWallet{}).
		Where("id = ? AND status = 'active'", fixture.walletID).Count(&active).Error; err != nil {
		t.Fatal(err)
	}
	if checkpoint.NextPosition != 102 || active != 1 {
		t.Fatalf("live handoff checkpoint/active = %d/%d, want 102/1", checkpoint.NextPosition, active)
	}
}
