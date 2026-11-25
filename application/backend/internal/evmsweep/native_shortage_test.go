package evmsweep

import (
	"context"
	"errors"
	"math/big"
	"testing"
	"time"

	"fiatless/internal/quarantine"
	"fiatless/internal/sqlfrag"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A sweep's final send reads its fee account's posted total by key, not every posting once per broadcast: 2,000 more
// postings on the account are not read, whatever the evidence says.
func TestSweepBroadcastSolvencyReadsThePostedTotalNotThePostings(t *testing.T) {
	t.Parallel()
	f := newTronTRC20SweepFixture(t)
	testutil.MustExec(t, f.db, `
		WITH audit AS (
		    INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at,
		        created_at)
		    SELECT gen_random_uuid(), 'system', 'shortage-test', 'test.native.adjust', 'project_asset_account', ?,
		           '{}'::jsonb, now(), now()
		      FROM generate_series(1, 2000)
		    RETURNING id)
		INSERT INTO project_asset_postings (
			id, project_asset_account_id, blockchain_id, chain_asset_id, direction, amount, raw_amount, role,
			source_type, audit_event_id, created_by, effective_at, created_at)
		SELECT gen_random_uuid(), ?, ?, ?, 'credit', 0.000001, '0.000001', 'adjustment', 'operator_adjustment',
		       audit.id, 'shortage-test', now(), now()
		  FROM audit`, f.accountID.String(), f.accountID, f.blockchainID, f.nativeAsset)
	state := sweepBroadcastState{Account: sweepBroadcastAccountRow{ID: f.accountID},
		Evidence: executionPlanEvidence{feeReservation: EVMSweepFeeReservation{
			ID: uuid.New(), Amount: testutil.MustParseExactAmount("1")}}}
	const reads = `SELECT COALESCE(sum(seq_tup_read + COALESCE(idx_tup_fetch, 0)), 0) FROM pg_stat_xact_user_tables
		WHERE relname = 'project_asset_postings'`
	var before, after int64
	var solvency error
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Raw(reads).Row().Scan(&before); err != nil {
			return err
		}
		solvency = requireSweepBroadcastSolvency(tx, state)
		return tx.Raw(reads).Row().Scan(&after)
	}); err != nil || !errors.Is(solvency, ErrInitialBroadcastConflict) || after != before {
		t.Fatalf("the solvency of a send whose hold is gone = %v (%v) after reading %d postings, want a conflict "+
			"reading none", solvency, err, after-before)
	}
}

func adjustProjectNative(t *testing.T, f *tronTRC20SweepFixture, direction, amount string) {
	t.Helper()
	auditID := uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at, created_at)
		VALUES (?, 'system', 'shortage-test', 'test.native.adjust', 'project_asset_account', ?, '{}'::jsonb, now(), now())`,
		auditID, f.accountID.String())
	testutil.MustExec(t, f.db, `
		INSERT INTO project_asset_postings (
			id, project_asset_account_id, blockchain_id, chain_asset_id, direction, amount, raw_amount, role,
			source_type, audit_event_id, created_by, effective_at, created_at
		) VALUES (?, ?, ?, ?, ?, ?::numeric, ?, 'adjustment', 'operator_adjustment', ?, 'shortage-test', now(), now())`,
		uuid.New(), f.accountID, f.blockchainID, f.nativeAsset, direction, amount, amount, auditID)
}

// Another customer's token-only invoice address, paid 50 USDT.
func tokenOnlyWallet(t *testing.T, f *tronTRC20SweepFixture, index int) uuid.UUID {
	t.Helper()
	key := newTronSweepKey(t)
	walletID, depositID := uuid.New(), uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO wallets (id, address, meta_id, "index", derivation_path, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, now(), now())`, walletID, key.Address(), f.metaID, index,
		"m/44'/195'/0'/0/"+big.NewInt(int64(index)).String())
	testutil.MustExec(t, f.db, `
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id, requested_address_type, actual_address_type, address, status,
			history_sync_status, history_sync_completed_at, max_attempts, next_attempt_at, requested_by, completed_at,
			created_at, updated_at
		) VALUES (?, ?, ?, ?, 'tron_base58check', 'tron_base58check', ?, 'active', 'completed',
			now() - interval '2 minutes', 10, NULL, 'shortage-test', now() - interval '2 minutes',
			now() - interval '3 minutes', now() - interval '2 minutes')`,
		depositID, f.blockchainID, walletID, "shortage-"+depositID.String(), key.Address())
	testutil.MustExec(t, f.db, `
		INSERT INTO deposit_wallet_requested_assets (deposit_wallet_id, blockchain_id, chain_asset_id, allowlist_revision, created_at)
		VALUES (?, ?, ?, 1, now() - interval '3 minutes')`, depositID, f.blockchainID, f.tokenAsset)
	f.creditWallet(t, walletID, key.Address(), f.tokenAsset, "50")
	f.node.token[key.Address()] = big.NewInt(50_000_000)
	return depositID
}

// The chain moves on each tick, so a sweep observed again would be planned again on a new block.
func shortageLaneTick(t *testing.T, f *tronTRC20SweepFixture) {
	t.Helper()
	ctx := context.Background()
	f.advanceHead(t)
	_ = f.worker.QueueSessions(ctx)
	_ = f.worker.PlanNext(ctx)
	_ = f.worker.ReserveNext(ctx)
	var charged []uuid.UUID
	if err := f.db.Raw(`SELECT id FROM evm_sweep_items WHERE blockchain_id = ? AND status = 'queued'
		AND attempt_count > 0`, f.blockchainID).Scan(&charged).Error; err != nil {
		t.Fatal(err)
	}
	for _, item := range charged {
		retryItemNow(t, f.consolidationCore, item, f.worker.nodeTimeout)
	}
}

// The gauge's own query, read as the runtime role the scrape uses.
func sweepsWaitingForNativeFunds(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) float64 {
	t.Helper()
	var waiting float64
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		var rows []struct {
			NetworkID string  `gorm:"column:network_id"`
			Items     float64 `gorm:"column:items"`
		}
		if err := runtime.Raw(sqlfrag.SweepsWaitingForNativeFunds).Scan(&rows).Error; err != nil {
			t.Fatalf("read the native-funds gauge: %v", err)
		}
		for _, row := range rows {
			if row.NetworkID == blockchainID.String() {
				waiting = row.Items
			}
		}
	})
	return waiting
}

// A project short of TRX for one two-leg hold fails every wallet alike: each waits uncharged, planned once, and the
// next reserve tick after the treasury is funded takes them with nobody pressing Retry.
func TestANativeShortageHoldsEverySweepUnchargedUntilTheProjectIsFunded(t *testing.T) {
	t.Parallel()
	f := newTronTRC20SweepFixture(t)
	f.worker.nodeTimeout = 3 * time.Second
	wallets := []uuid.UUID{f.depositID, tokenOnlyWallet(t, f, 7), tokenOnlyWallet(t, f, 8)}

	// 0.5 TRX left: below one two-leg USDT hold of 0.72042 TRX.
	adjustProjectNative(t, f, "debit", "99.5")
	for tick := 0; tick < 3*quarantine.Threshold; tick++ {
		shortageLaneTick(t, f)
	}
	for index, wallet := range wallets {
		var item struct {
			Status       string `gorm:"column:status"`
			AttemptCount int    `gorm:"column:attempt_count"`
			FailureCode  string `gorm:"column:failure_code"`
			Plans        int64  `gorm:"column:plans"`
		}
		if err := f.db.Raw(`
			SELECT item.status, item.attempt_count, COALESCE(item.failure_code, '') AS failure_code,
			       (SELECT count(*) FROM evm_sweep_erc20_plans AS plan WHERE plan.evm_sweep_item_id = item.id) AS plans
			  FROM evm_sweep_items AS item
			 WHERE item.deposit_wallet_id = ? AND item.chain_asset_id = ?`, wallet, f.tokenAsset).
			Scan(&item).Error; err != nil {
			t.Fatal(err)
		}
		if item.Status != "queued" || item.AttemptCount != 0 || item.FailureCode != "" {
			t.Fatalf("wallet %d during the shortage: %s with %d attempts (%q), want queued and uncharged",
				index, item.Status, item.AttemptCount, item.FailureCode)
		}
		if item.Plans != 1 {
			t.Fatalf("wallet %d was planned %d times while the project could not hold its fee, want once",
				index, item.Plans)
		}
		if state := testutil.SetAsideState(t, f.db, quarantine.SweepItem, wallet); state != "none" {
			t.Fatalf("wallet %d counts toward setting it aside: %s", index, state)
		}
	}
	if waiting := sweepsWaitingForNativeFunds(t, f.db, f.blockchainID); waiting != 3 {
		t.Fatalf("fiatless_sweeps_waiting_for_native_funds reads %v, want the 3 waiting sweeps", waiting)
	}

	// The exit the runbook names: fund the treasury and Count it, which credits the project's TRX.
	adjustProjectNative(t, f, "credit", "100")
	shortageLaneTick(t, f)
	if reserved := f.scalar(t, `SELECT count(*) FROM evm_sweep_items WHERE blockchain_id = ? AND chain_asset_id = ?
		AND status = 'reserved'`, f.blockchainID, f.tokenAsset); reserved != 1 {
		t.Fatalf("%d sweeps reserved after the project was funded, want the first of the waiting three", reserved)
	}
	if waiting := sweepsWaitingForNativeFunds(t, f.db, f.blockchainID); waiting != 0 {
		t.Fatalf("fiatless_sweeps_waiting_for_native_funds reads %v once funded, want 0", waiting)
	}
	if rows := f.scalar(t, `SELECT count(*) FROM lane_item_quarantine`); rows != 0 {
		t.Fatalf("the shortage left %d set-aside rows", rows)
	}
}
