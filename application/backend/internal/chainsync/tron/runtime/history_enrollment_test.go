package runtime_test

import (
	"context"
	"testing"
	"time"

	core "fiatless/pkg/proto/tron/core"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	chaintron "fiatless/internal/chainsync/tron"
	tronruntime "fiatless/internal/chainsync/tron/runtime"
	"fiatless/internal/historybackfill"
	historytron "fiatless/internal/historybackfill/tron"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
)

// Total zero with zero rows: the only empty answer the adapter's coverage check accepts.
type emptyDiscovery struct{}

func (emptyDiscovery) BlocksForAddress(
	context.Context, string, int64, int, int,
) (historytron.DiscoveryPage, error) {
	return historytron.DiscoveryPage{Exhausted: true}, nil
}

func (emptyDiscovery) BlocksForToken(
	context.Context, string, string, int64, int, int,
) (historytron.DiscoveryPage, error) {
	return historytron.DiscoveryPage{Exhausted: true}, nil
}

// Past any boundary: the pre-cutover wallet has no floor, so its walk waits for this.
func (emptyDiscovery) IndexedThrough(context.Context) (int64, error) {
	return 1 << 40, nil
}

// Drives the task Tasks would schedule, so dropping enrollment from the composition fails here.
func TestTheHistoryTaskEnrollsAPreCutoverWallet(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)
	node := &fakeNode{
		head:   1,
		blocks: nileChain(t),
		infos:  map[int64][]*core.TransactionInfo{0: {}, 1: {}},
	}
	config := testConfig("tron-history-enrollment-test")
	config.HistoryMaximumAttempts = 5
	config.History = historybackfill.DefaultConfig()
	bundle, err := tronruntime.New(db, node, tronruntime.Network{
		BlockchainID: blockchainID, Reference: tronruntime.NileReference,
		HistoryDiscovery: emptyDiscovery{},
	}, config)
	if err != nil {
		t.Fatalf("compose Tron runtime: %v", err)
	}
	ctx := context.Background()
	if err := bundle.Provision(ctx); err != nil {
		t.Fatalf("provision Tron runtime: %v", err)
	}

	// The wallet exists BEFORE any history work: this is the pre-cutover shape.
	walletID := seedActiveTronWallet(t, db, blockchainID)
	seedTronHistoryCheckpoint(t, db, blockchainID)

	task := bundle.HistoryTask()
	if task == nil {
		t.Fatal("a provisioned runtime with a discovery source produced no history task")
	}
	for cycle := 0; cycle < 4; cycle++ {
		if err := task.Do(ctx); err != nil {
			t.Fatalf("history cycle %d: %v", cycle, err)
		}
	}

	var deposit models.DepositWallet
	if err := db.First(&deposit, "id = ?", walletID).Error; err != nil {
		t.Fatalf("read the deposit wallet: %v", err)
	}
	if deposit.HistorySyncStatus != models.DepositHistorySyncStatusCompleted {
		var jobs int64
		_ = db.Table("history_backfill_jobs").
			Where("deposit_wallet_id = ?", walletID).Count(&jobs).Error
		t.Fatalf("a pre-cutover wallet is still %q after four history cycles (jobs: %d); "+
			"every consolidation query requires 'completed'", deposit.HistorySyncStatus, jobs)
	}
}

func TestEnrollmentIsIdempotentAcrossRestarts(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)
	node := &fakeNode{
		head: 1, blocks: nileChain(t),
		infos: map[int64][]*core.TransactionInfo{0: {}, 1: {}},
	}
	config := testConfig("tron-history-restart-test")
	config.HistoryMaximumAttempts = 5
	config.History = historybackfill.DefaultConfig()
	bundle, err := tronruntime.New(db, node, tronruntime.Network{
		BlockchainID: blockchainID, Reference: tronruntime.NileReference,
		HistoryDiscovery: emptyDiscovery{},
	}, config)
	if err != nil {
		t.Fatalf("compose Tron runtime: %v", err)
	}
	ctx := context.Background()
	if err := bundle.Provision(ctx); err != nil {
		t.Fatalf("provision Tron runtime: %v", err)
	}
	walletID := seedActiveTronWallet(t, db, blockchainID)
	seedTronHistoryCheckpoint(t, db, blockchainID)

	task := bundle.HistoryTask()
	for cycle := 0; cycle < 8; cycle++ {
		if err := task.Do(ctx); err != nil {
			t.Fatalf("history cycle %d: %v", cycle, err)
		}
	}
	var jobs int64
	if err := db.Table("history_backfill_jobs").
		Where("deposit_wallet_id = ?", walletID).Count(&jobs).Error; err != nil {
		t.Fatalf("count history jobs: %v", err)
	}
	if jobs != 1 {
		t.Fatalf("history jobs = %d after eight cycles, want exactly one; repeated "+
			"enrollment either collides on the generation key or double-imports", jobs)
	}
}

func seedActiveTronWallet(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) uuid.UUID {
	t.Helper()
	now := time.Now().UTC()
	walletID, metaID := uuid.New(), uuid.New()
	address := "TQ5NMqJjhpQGK7YJbESmJXNycVWtRdEtSV"
	addressType := "tron_base58"
	if err := db.Omit(clause.Associations).Create(&models.WalletMeta{
		ID: metaID, MainWallet: address, BlockchainID: blockchainID,
	}).Error; err != nil {
		t.Fatalf("seed wallet meta: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.Wallet{
		ID: walletID, Address: address, MetaID: metaID, Index: 1,
		DerivationPath: "m/44'/195'/0'/0/1",
	}).Error; err != nil {
		t.Fatalf("seed wallet: %v", err)
	}
	attached := walletID
	if err := db.Omit(clause.Associations).Create(&models.DepositWallet{
		ID: walletID, BlockchainID: blockchainID,
		ExternalID:           "tron-history-" + walletID.String(),
		RequestedAddressType: addressType, ActualAddressType: &addressType,
		Address: &address, WalletID: &attached,
		Status:            models.DepositWalletStatusActive,
		HistorySyncStatus: models.DepositHistorySyncStatusPending,
		MaxAttempts:       5, CompletedAt: &now,
		RequestedBy: "tron-history-enrollment-test", CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed deposit wallet: %v", err)
	}
	// Read back Provision's asset and revision: the insert guard refuses any revision but the asset state's.
	var asset struct {
		ID       uuid.UUID `gorm:"column:id"`
		Revision int64     `gorm:"column:registered_revision"`
	}
	if err := db.Raw(`
		SELECT id, registered_revision FROM chain_assets
		WHERE blockchain_id = ? AND asset_key = 'native'
	`, blockchainID).Scan(&asset).Error; err != nil || asset.ID == uuid.Nil {
		t.Fatalf("read the provisioned native asset: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.DepositWalletRequestedAsset{
		DepositWalletID: walletID, BlockchainID: blockchainID,
		ChainAssetID: asset.ID, AllowlistRevision: asset.Revision, CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed requested asset: %v", err)
	}
	return walletID
}

// Enrollment refuses a stale checkpoint, and a freshly provisioned one has never scanned.
func seedTronHistoryCheckpoint(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) {
	t.Helper()
	now := time.Now().UTC()
	hash := "0x1a00000000000000000000000000000000000000000000000000000000000000"
	if err := db.Exec(`
		UPDATE chain_sync_checkpoints
		SET next_position = 2, last_block_hash = ?, observed_position = 1,
		    observed_hash = ?, node_heads_observed_at = ?, last_successful_scan_at = ?,
		    scanner_stale = false, scanner_lag = 0
		WHERE blockchain_id = ? AND stream = ?
	`, hash, hash, now, now, blockchainID, chaintron.Stream).Error; err != nil {
		t.Fatalf("make the Tron checkpoint healthy: %v", err)
	}
}
