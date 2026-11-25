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
	testutil.Budget(t)
	plansMoreWalletsThanItsClaimBudgetHasPages(t, TronSweepTaskConfig{}.WorkerConfig().PlanningPageSize)
}

// The per-commit copy: in pages of 10, 201 wallets still outnumber the claim budget's pages.
func TestTheChainSweepPlansMoreSmallPagesThanItsClaimBudgetHas(t *testing.T) {
	t.Parallel()
	plansMoreWalletsThanItsClaimBudgetHasPages(t, 10)
}

func plansMoreWalletsThanItsClaimBudgetHasPages(t *testing.T, pageSize int) {
	t.Helper()
	production := TronSweepTaskConfig{}.WorkerConfig()
	// One page a claim: only then do the pages outnumber the budget.
	production.PlanningPagesPerClaim, production.PlanningPageSize = 1, pageSize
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

// R25-SCALE-8: a claim pages on inside its lease. One page per two-minute lease planned 100,000 wallets in about 13 h.
func TestAChainPlanningClaimPlansPageAfterPageInsideItsLease(t *testing.T) {
	testutil.Budget(t)
	production := TronSweepTaskConfig{}.WorkerConfig()
	fixture := newTronSweepFixture(t)
	wallets := production.PlanningPageSize*20 + 1 // the fixture's funded wallet too
	bulkTronDepositWallets(t, fixture, wallets-1)
	session := func() (status string, claims, items int64) {
		var row struct {
			Status string `gorm:"column:status"`
			Claims int64  `gorm:"column:lease_fencing_token"`
			Items  int64  `gorm:"column:items"`
		}
		if err := fixture.db.Raw(`
			SELECT status, lease_fencing_token,
			       (SELECT count(*) FROM evm_sweep_items WHERE session_id = session.id) AS items
			  FROM evm_sweep_sessions AS session
			 WHERE blockchain_id = ? AND chain_asset_id = ?`, fixture.blockchainID, fixture.nativeAsset).
			Scan(&row).Error; err != nil {
			t.Fatal(err)
		}
		return row.Status, row.Claims, row.Items
	}
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		planner := func(pageSize int) *TronSweepWorker {
			policies := tronSweepPolicies(t)
			store, err := NewStore(runtime, policies)
			if err != nil {
				t.Fatal(err)
			}
			executions, err := NewTronExecutionStore(runtime, policies, tronSweepFixtureResolver{key: fixture.deposit})
			if err != nil {
				t.Fatal(err)
			}
			config := production
			config.PlanningPageSize = pageSize
			worker, err := NewTronSweepWorker(store, executions, fixture.worker.observation,
				fixture.worker.planning, fixture.broadcaster, config)
			if err != nil {
				t.Fatal(err)
			}
			return worker
		}
		ctx := context.Background()
		if err := planner(production.PlanningPageSize).QueueSessions(ctx); err != nil {
			t.Fatalf("queue sessions: %v", err)
		}

		// Pages of 10 outlast a run with 2 s to go: it stops at half the run, never on a page its deadline cuts.
		short, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		started := time.Now()
		if err := planner(10).PlanNext(short); err != nil {
			t.Fatalf("a planning run with 2 s to go returned %v, want it to stop inside its run", err)
		}
		status, claims, items := session()
		t.Logf("a run with 2 s to go planned %d of %d wallets in %s", items, wallets,
			time.Since(started).Round(time.Millisecond))
		if status != "planning" || claims != 1 || items == 0 || items >= int64(wallets) {
			t.Fatalf("a run with 2 s to go left the session %s after %d claims with %d of %d items", status, claims,
				items, wallets)
		}
		if err := fixture.db.Exec(`
			UPDATE evm_sweep_sessions SET lease_expires_at = lease_acquired_at + INTERVAL '1 microsecond'
			 WHERE blockchain_id = ? AND chain_asset_id = ? AND status = 'planning'`,
			fixture.blockchainID, fixture.nativeAsset).Error; err != nil {
			t.Fatal(err)
		}

		started = time.Now()
		if err := planner(production.PlanningPageSize).PlanNext(ctx); err != nil {
			t.Fatalf("plan: %v", err)
		}
		status, claims, items = session()
		t.Logf("%d wallets: the next claim planned the rest in %s, session %s after %d claims", wallets,
			time.Since(started).Round(time.Millisecond), status, claims)
		if status != "planned" || claims != 2 || items != int64(wallets) {
			t.Fatalf("the next claim left the session %s after %d claims with %d of %d items, want every page in it",
				status, claims, items, wallets)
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
