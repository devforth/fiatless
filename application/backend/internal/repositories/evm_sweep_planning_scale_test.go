package repositories_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"fiatless/internal/evmsweep"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// A session plans one page per claim, so a claim budget spent by progress capped how many wallets an asset could have.
func TestTheEVMSweepPlansMoreWalletsThanItsClaimBudgetHasPages(t *testing.T) {
	t.Parallel()
	// As internal/app/chains/evm_sweep_config.go composes the lane.
	production := evmsweep.SweepTaskConfig{
		Owner: "fiatless-evm-sweep", LeaseDuration: 2 * time.Minute,
		PlanningPageSize: 250, PollInterval: 30 * time.Second,
	}
	db := testutil.NewPostgresDB(t)
	asset := seedOutboundAssetFixture(t, db)
	ensureSweepFixtureEnabled(t, db, asset)
	wallets := production.PlanningPageSize*20 + 1
	bulkSweepDepositWallets(t, db, asset, wallets)

	var session models.EVMSweepSession
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		config := production.WorkerConfig()
		// One page a claim: only then do the pages outnumber the budget.
		config.PlanningPagesPerClaim = 1
		worker := newSweepWorkerWithConfig(
			t, runtime, asset, &unobservableSweepNode{}, &preparationResolver{}, config,
		)
		ctx := context.Background()
		if err := worker.QueueSessions(ctx); err != nil {
			t.Fatalf("queue sessions: %v", err)
		}
		if err := db.Take(&session, "blockchain_id = ? AND chain_asset_id = ?",
			asset.BlockchainID, asset.NativeAssetID).Error; err != nil {
			t.Fatalf("load the native session: %v", err)
		}
		if wallets <= production.PlanningPageSize*session.MaxAttempts {
			t.Fatalf("%d wallets fit in %d claims of %d, so the budget is never at stake",
				wallets, session.MaxAttempts, production.PlanningPageSize)
		}

		sessionID := session.ID
		for tick := 0; session.Status != models.EVMSweepSessionStatusPlanned &&
			session.Status != models.EVMSweepSessionStatusFailed; tick++ {
			if tick > 3*session.MaxAttempts {
				t.Fatalf("planning never ended after %d ticks", tick)
			}
			if err := worker.PlanNext(ctx); err != nil {
				t.Fatalf("tick %d: plan: %v", tick, err)
			}
			// In production the next page waits out the lease.
			if err := db.Exec(`
				UPDATE evm_sweep_sessions SET lease_expires_at = lease_acquired_at + INTERVAL '1 microsecond'
				 WHERE id = ? AND status = 'planning'`, sessionID).Error; err != nil {
				t.Fatal(err)
			}
			session = models.EVMSweepSession{}
			if err := db.Take(&session, "id = ?", sessionID).Error; err != nil {
				t.Fatal(err)
			}
		}
	})

	if session.Status != models.EVMSweepSessionStatusPlanned {
		failure := ""
		if session.FailureCode != nil {
			failure = *session.FailureCode
		}
		t.Fatalf("a %d-wallet session ended %s/%s after %d claims (budget %d)",
			wallets, session.Status, failure, session.LeaseFencingToken, session.MaxAttempts)
	}
	if session.LeaseFencingToken <= int64(session.MaxAttempts) {
		t.Fatalf("planning took %d claims, not more than the budget of %d",
			session.LeaseFencingToken, session.MaxAttempts)
	}
	var items struct {
		Total  int `gorm:"column:total"`
		Queued int `gorm:"column:queued"`
	}
	if err := db.Raw(`
		SELECT count(*) AS total, count(*) FILTER (WHERE status = 'queued') AS queued
		  FROM evm_sweep_items WHERE session_id = ?`, session.ID).Scan(&items).Error; err != nil {
		t.Fatal(err)
	}
	if items.Total != wallets || items.Queued != wallets {
		t.Fatalf("the planned session holds %+v, want all %d wallets queued", items, wallets)
	}
}

// R25-SCALE-8: one claim pages on inside its lease, as composed for production.
func TestAnEVMPlanningClaimPlansEveryPageInsideItsLease(t *testing.T) {
	t.Parallel()
	production := evmsweep.SweepTaskConfig{
		Owner: "fiatless-evm-sweep", LeaseDuration: 2 * time.Minute,
		PlanningPageSize: 250, PollInterval: 30 * time.Second,
	}
	db := testutil.NewPostgresDB(t)
	asset := seedOutboundAssetFixture(t, db)
	ensureSweepFixtureEnabled(t, db, asset)
	wallets := production.PlanningPageSize*20 + 1
	bulkSweepDepositWallets(t, db, asset, wallets)

	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		worker := newSweepWorkerWithConfig(
			t, runtime, asset, &unobservableSweepNode{}, &preparationResolver{}, production.WorkerConfig(),
		)
		ctx := context.Background()
		if err := worker.QueueSessions(ctx); err != nil {
			t.Fatalf("queue sessions: %v", err)
		}
		// A tick claims one session, native or token first: two take both.
		for tick := range 2 {
			if err := worker.PlanNext(ctx); err != nil {
				t.Fatalf("tick %d: plan: %v", tick, err)
			}
		}
	})

	var session models.EVMSweepSession
	if err := db.Take(&session, "blockchain_id = ? AND chain_asset_id = ?",
		asset.BlockchainID, asset.NativeAssetID).Error; err != nil {
		t.Fatalf("load the native session: %v", err)
	}
	var items int64
	if err := db.Model(&models.EVMSweepItem{}).Where("session_id = ?", session.ID).Count(&items).Error; err != nil {
		t.Fatal(err)
	}
	if session.Status != models.EVMSweepSessionStatusPlanned || session.LeaseFencingToken != 1 ||
		items != int64(wallets) {
		t.Fatalf("two ticks left the native session %s after %d claims with %d of %d items, want every page in one claim",
			session.Status, session.LeaseFencingToken, items, wallets)
	}
}

// Active, history-complete deposit wallets that requested the native asset, as the API opens them.
func bulkSweepDepositWallets(t *testing.T, db *gorm.DB, asset outboundAssetFixture, count int) {
	t.Helper()
	metadata := sweepWalletMeta(t, db, asset.BlockchainID)
	createdAt := time.Now().UTC().Add(-time.Minute).Truncate(time.Microsecond)
	completedAt := createdAt.Add(time.Second)
	addressType := "evm_hex"
	wallets := make([]models.Wallet, 0, count)
	deposits := make([]models.DepositWallet, 0, count)
	requested := make([]models.DepositWalletRequestedAsset, 0, count)
	for i := range count {
		index := uint32(1000 + i)
		address := fmt.Sprintf("0x%040x", 0x7a0000+i)
		walletID, depositID := uuid.New(), uuid.New()
		wallets = append(wallets, models.Wallet{
			ID: walletID, Address: address, MetaID: metadata.ID, Index: index,
			DerivationPath: fmt.Sprintf("m/44'/60'/0'/0/%d", index), CreatedAt: createdAt, UpdatedAt: createdAt,
		})
		deposits = append(deposits, models.DepositWallet{
			ID: depositID, BlockchainID: asset.BlockchainID, WalletID: &walletID,
			ExternalID: "bulk-" + depositID.String(), RequestedAddressType: addressType,
			ActualAddressType: &addressType, Address: &address, Status: models.DepositWalletStatusActive,
			HistorySyncStatus: models.DepositHistorySyncStatusCompleted, HistorySyncCompletedAt: &completedAt,
			MaxAttempts: 10, RequestedBy: "bulk-sweep-test", CompletedAt: &completedAt,
			CreatedAt: createdAt, UpdatedAt: completedAt,
		})
		requested = append(requested, models.DepositWalletRequestedAsset{
			DepositWalletID: depositID, BlockchainID: asset.BlockchainID,
			ChainAssetID: asset.NativeAssetID, AllowlistRevision: 1, CreatedAt: createdAt,
		})
	}
	for _, batch := range []any{&wallets, &deposits, &requested} {
		if err := db.Omit(clause.Associations).CreateInBatches(batch, 500).Error; err != nil {
			t.Fatalf("bulk-create deposit wallets: %v", err)
		}
	}
}
