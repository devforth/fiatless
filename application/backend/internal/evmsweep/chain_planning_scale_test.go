package evmsweep

import (
	"context"
	"fmt"
	"testing"
	"time"

	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// The chain worker Tron, Solana and XRPL share, with the production schedule: planning pages must not spend the claim budget.
func TestTheChainSweepPlansMoreWalletsThanItsClaimBudgetHasPages(t *testing.T) {
	production := TronSweepTaskConfig{}.WorkerConfig()
	fixture := newTronSweepFixture(t)
	bulkTronDepositWallets(t, fixture, production.PlanningPageSize*20)
	wallets := production.PlanningPageSize*20 + 1 // the fixture's funded wallet too

	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		policies := tronSweepPolicies(t)
		store, err := NewStore(runtime, policies)
		if err != nil {
			t.Fatal(err)
		}
		executions, err := NewTronExecutionStore(runtime, policies, tronSweepFixtureResolver{key: fixture.deposit})
		if err != nil {
			t.Fatal(err)
		}
		worker, err := NewTronSweepWorker(store, executions, fixture.worker.observation,
			fixture.worker.planning, fixture.broadcaster, production)
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		if err := worker.QueueSessions(ctx); err != nil {
			t.Fatalf("queue sessions: %v", err)
		}
		sessionID := uuid.MustParse(fixture.text(t, `
			SELECT id::text FROM evm_sweep_sessions
			 WHERE blockchain_id = ? AND chain_asset_id = ? AND completed_at IS NULL`,
			fixture.blockchainID, fixture.nativeAsset))
		budget := int(fixture.scalar(t, `SELECT max_attempts FROM evm_sweep_sessions WHERE id = ?`, sessionID))
		if wallets <= production.PlanningPageSize*budget {
			t.Fatalf("%d wallets fit in %d claims of %d, so the budget is never at stake",
				wallets, budget, production.PlanningPageSize)
		}

		status := ""
		for tick := 0; status != "planned" && status != "failed"; tick++ {
			if tick > 3*budget {
				t.Fatalf("planning never ended after %d ticks", tick)
			}
			if err := worker.PlanNext(ctx); err != nil {
				t.Fatalf("tick %d: plan: %v", tick, err)
			}
			// In production the next page waits out the lease.
			if err := fixture.db.Exec(`
				UPDATE evm_sweep_sessions SET lease_expires_at = lease_acquired_at + INTERVAL '1 microsecond'
				 WHERE id = ? AND status = 'planning'`, sessionID).Error; err != nil {
				t.Fatal(err)
			}
			status = fixture.text(t, `SELECT status FROM evm_sweep_sessions WHERE id = ?`, sessionID)
		}

		if status != "planned" {
			t.Fatalf("a %d-wallet session ended %s/%s", wallets, status, fixture.text(t,
				`SELECT COALESCE(failure_code, '') FROM evm_sweep_sessions WHERE id = ?`, sessionID))
		}
		if claims := fixture.scalar(t, `SELECT lease_fencing_token FROM evm_sweep_sessions WHERE id = ?`,
			sessionID); claims <= int64(budget) {
			t.Fatalf("planning took %d claims, not more than the budget of %d", claims, budget)
		}
		if queued := fixture.scalar(t, `
			SELECT count(*) FROM evm_sweep_items WHERE session_id = ? AND status = 'queued'`,
			sessionID); queued != int64(wallets) {
			t.Fatalf("the planned session queued %d of %d wallets", queued, wallets)
		}
		if funded := fixture.text(t, `
			SELECT status FROM evm_sweep_items WHERE session_id = ? AND deposit_wallet_id = ?`,
			sessionID, fixture.depositID); funded != "queued" {
			t.Fatalf("the funded wallet's item is %q", funded)
		}
		if err := worker.ReserveNext(ctx); err != nil {
			t.Fatalf("reserve: %v", err)
		}
		if observed := fixture.scalar(t, `
			SELECT count(*) FROM evm_sweep_balance_observations WHERE blockchain_id = ?`,
			fixture.blockchainID); observed == 0 {
			t.Fatal("the planned session fed the reservation lane nothing")
		}
	})
}

// Active, history-complete Tron deposit wallets that requested TRX, as the API opens them.
func bulkTronDepositWallets(t *testing.T, fixture *tronSweepFixture, count int) {
	t.Helper()
	createdAt := time.Now().UTC().Add(-3 * time.Minute).Truncate(time.Microsecond)
	completedAt := createdAt.Add(time.Minute)
	addressType := "tron_base58check"
	wallets := make([]models.Wallet, 0, count)
	deposits := make([]models.DepositWallet, 0, count)
	requested := make([]models.DepositWalletRequestedAsset, 0, count)
	for i := range count {
		index := uint32(2 + i)
		address := newTronSweepKey(t).Address()
		walletID, depositID := uuid.New(), uuid.New()
		wallets = append(wallets, models.Wallet{
			ID: walletID, Address: address, MetaID: fixture.metaID, Index: index,
			DerivationPath: fmt.Sprintf("m/44'/195'/0'/0/%d", index), CreatedAt: createdAt, UpdatedAt: createdAt,
		})
		deposits = append(deposits, models.DepositWallet{
			ID: depositID, BlockchainID: fixture.blockchainID, WalletID: &walletID,
			ExternalID: "bulk-tron-" + depositID.String(), RequestedAddressType: addressType,
			ActualAddressType: &addressType, Address: &address, Status: models.DepositWalletStatusActive,
			HistorySyncStatus: models.DepositHistorySyncStatusCompleted, HistorySyncCompletedAt: &completedAt,
			MaxAttempts: 10, RequestedBy: "bulk-sweep-test", CompletedAt: &completedAt,
			CreatedAt: createdAt, UpdatedAt: completedAt,
		})
		requested = append(requested, models.DepositWalletRequestedAsset{
			DepositWalletID: depositID, BlockchainID: fixture.blockchainID,
			ChainAssetID: fixture.nativeAsset, AllowlistRevision: 1, CreatedAt: createdAt,
		})
	}
	for _, batch := range []any{&wallets, &deposits, &requested} {
		if err := fixture.db.Omit(clause.Associations).CreateInBatches(batch, 500).Error; err != nil {
			t.Fatalf("bulk-create Tron deposit wallets: %v", err)
		}
	}
}
