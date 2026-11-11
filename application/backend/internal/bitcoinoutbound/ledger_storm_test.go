package bitcoinoutbound

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"fiatless/internal/bitcoinutxo"
	"fiatless/internal/outbound"
	"fiatless/internal/sqlfrag"
	"fiatless/internal/testutil"
	"fiatless/internal/treasurycustody"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// count postings of a satoshi on the fixture's account, as dust deposits leave them: each posts once.
func (f *outboundFixture) dustPostings(t *testing.T, count int) {
	t.Helper()
	mustExec(t, f.db, `
		WITH audit AS (
		    INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at)
		    SELECT gen_random_uuid(), 'admin_user', 'operator@example.test', 'outbound.balance.adjustment',
		           'project_asset_account', gen_random_uuid()::text, '{"safe":true}'::jsonb, now()
		      FROM generate_series(1, ?)
		    RETURNING id)
		INSERT INTO project_asset_postings (id, project_asset_account_id, blockchain_id, chain_asset_id, direction,
		    amount, raw_amount, role, source_type, audit_event_id, created_by, effective_at)
		SELECT gen_random_uuid(), account.id, account.blockchain_id, account.chain_asset_id, 'credit', 0.00000001,
		       '0.00000001', 'adjustment', 'operator_adjustment', audit.id, 'operator@example.test', now()
		  FROM audit, project_asset_accounts AS account WHERE account.chain_asset_id = ?`, count, f.assetID)
}

// The scans of project_asset_postings the transaction has made so far, plus the backend's earlier ones not yet flushed
// to the shared stats: count from a baseline taken in the same transaction.
func postingReads(t *testing.T, tx *gorm.DB) int64 {
	t.Helper()
	var scans int64
	if err := tx.Raw(`
		SELECT COALESCE(sum(seq_scan + COALESCE(idx_scan, 0)), 0) FROM pg_stat_xact_user_tables
		 WHERE relname = 'project_asset_postings'`).Row().Scan(&scans); err != nil {
		t.Fatalf("count the transaction's posting scans: %v", err)
	}
	return scans
}

// Attacker-sized: dust deposits leave the ledger 150,000 postings, and 1,000 payouts the treasury cannot fund wait, on
// statistics from before both. Every payout gate reads each asset's posted total by key (migration 125), so a cycle
// holds all of them back inside its budget and its claim scans no posting; summed per payout, it read every posting
// once per payout (9.3 s at 156,000 postings and 50 payouts; 3.5 minutes at 1,000,000 and 500). The payout the
// treasury can fund then pays inside the same budget.
func TestAThousandPayoutsWaitPastAHundredAndFiftyThousandPostings(t *testing.T) {
	if testing.Short() {
		t.Skip("seeds 150,000 postings")
	}
	budget := LeaseDuration / 4
	f := newOutboundFixture(t)
	f.freezeYoungStatistics(t)
	for _, table := range []string{"project_asset_postings", "project_asset_account_balances", "withdrawals"} {
		mustExec(t, f.db, `ALTER TABLE `+table+` SET (autovacuum_enabled = false)`)
	}
	for range 999 {
		f.seedWithdrawal(t, "0.005")
	}
	f.fund(t, "0x"+nonPalindromicTxID, 0, 100_000)
	f.dustPostings(t, 150_000)
	worker := f.worker(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10})

	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	started := time.Now()
	if err := worker.ProcessNext(ctx); err != nil {
		t.Fatalf("the payouts' cycle after %s: %v", time.Since(started), err)
	}
	t.Logf("1,000 payouts were held back past 150,000 postings in %s", time.Since(started))
	if got := f.scalar(t, `
		SELECT count(*) FILTER (WHERE status = 'queued' AND last_error = ?) || '/' || count(*) FROM withdrawals
		 WHERE blockchain_id = ?`, string(CodeTreasuryFundsInsufficient), f.blockchainID); got != "1000/1000" {
		t.Fatalf("held back with the treasury's code / payouts = %s, want 1000/1000", got)
	}

	if err := f.db.Transaction(func(tx *gorm.DB) error {
		before := postingReads(t, tx)
		store, err := NewStore(tx)
		if err != nil {
			return err
		}
		if _, err := store.claimFundable(context.Background(), "worker-1", []uuid.UUID{f.blockchainID},
			time.Minute, feeGate{rate: 10, inputVBytes: worker.inputVBytes}); !errors.Is(err, ErrNoWork) {
			t.Fatalf("the claim over 1,000 held payouts = %v, want no work", err)
		}
		if scans := postingReads(t, tx) - before; scans != 0 {
			t.Fatalf("the claim scanned project_asset_postings %d times; the gates read each total by key", scans)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	f.fund(t, "0x"+nonPalindromicTxID, 1, 900_000)
	ctx, cancel = context.WithTimeout(context.Background(), budget)
	defer cancel()
	started = time.Now()
	if err := worker.ProcessNext(ctx); err != nil {
		t.Fatalf("the funded payout's cycle after %s: %v", time.Since(started), err)
	}
	t.Logf("a funded payout was claimed, reserved and sent past 150,000 postings in %s", time.Since(started))
	if got := f.scalar(t, `SELECT count(*) FROM withdrawals WHERE status = 'broadcast'`); got != "1" {
		t.Fatalf("broadcast payouts = %s, want 1", got)
	}
}

// Every reader of a ledger account's posted total reads it by key (migration 125), whatever the postings: the payout
// gate, a payout's check before it is signed, the treasury page with the merchant API's balances under it, and the
// sweeps' native fee gate.
func TestEveryLedgerReaderReadsThePostedTotalByKey(t *testing.T) {
	f := newOutboundFixture(t)
	f.fund(t, "0x"+nonPalindromicTxID, 0, 900_000)
	f.dustPostings(t, 3)
	f.walletMetaID = uuid.New()
	mustExec(t, f.db, `INSERT INTO wallet_meta (id, main_wallet, blockchain_id) VALUES (?, ?, ?)`,
		f.walletMetaID, f.treasury, f.blockchainID)
	fees, err := NewPolicyFeeSource(staticEstimator(0.0001), bitcoinutxo.FeeRatePolicy{
		ConfirmationTarget: 6, MinimumSatPerVByte: 1, MaximumSatPerVByte: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	worker := f.worker(t, &stubNode{}, fees)
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		before := postingReads(t, tx)
		store, err := NewStore(tx)
		if err != nil {
			return err
		}
		if _, err := store.claimFundable(context.Background(), "worker-1", []uuid.UUID{f.blockchainID},
			time.Minute, feeGate{rate: 10, inputVBytes: worker.inputVBytes}); err != nil {
			t.Fatalf("the gate over a payout the ledger and the treasury cover: %v", err)
		}
		if err := outbound.CheckLedger(tx, f.withdrawalID, nil); err != nil {
			t.Fatalf("the check before signing: %v", err)
		}
		networks, err := treasurycustody.Overview(context.Background(), tx, worker.PayoutCeilings())
		if err != nil {
			t.Fatalf("the treasury overview: %v", err)
		}
		var confirmed, available string
		for _, network := range networks {
			for _, asset := range network.Assets {
				if asset.AssetID == f.assetID {
					confirmed, available = asset.Ledger.Confirmed, asset.Ledger.Available
				}
			}
		}
		var holdable string
		if err := tx.Raw(`SELECT trim_scale(atomic)::text FROM (`+sqlfrag.NativeHoldable("account.blockchain_id = ?")+
			`) AS holdable`, f.blockchainID).Row().Scan(&holdable); err != nil {
			t.Fatalf("the sweeps' native fee gate: %v", err)
		}
		// One BTC and three satoshi posted; the claim holds nothing until its payout is prepared.
		if confirmed != "1.00000003" || available != "1.00000003" || holdable != "100000003" {
			t.Fatalf("ledger confirmed/available/holdable = %s/%s/%s, want 1.00000003/1.00000003/100000003",
				confirmed, available, holdable)
		}
		if scans := postingReads(t, tx) - before; scans != 0 {
			t.Fatalf("the ledger's readers scanned project_asset_postings %d times; each reads the total by key", scans)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// Two logins post to one account at once, a posting per statement: the total the statements keep stays the sum of the
// postings, as the account row every posting locks serialises them.
func TestTwoWritersAtOnceKeepTheAccountsTotalExact(t *testing.T) {
	f := newOutboundFixture(t)
	var wait sync.WaitGroup
	for writer := range 2 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			runtime, err := gorm.Open(postgres.Open(testutil.PostgresRoleDSN(t, f.db, testutil.PostgresRuntimeRole)),
				&gorm.Config{Logger: logger.Discard})
			if err != nil {
				t.Errorf("writer %d: %v", writer, err)
				return
			}
			defer func() {
				if raw, err := runtime.DB(); err == nil {
					_ = raw.Close()
				}
			}()
			for range 25 {
				if err := runtime.Exec(`
					WITH audit AS (
					    INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at)
					    VALUES (gen_random_uuid(), 'admin_user', 'operator@example.test', 'outbound.balance.adjustment',
					            'project_asset_account', gen_random_uuid()::text, '{"safe":true}'::jsonb, now())
					    RETURNING id)
					INSERT INTO project_asset_postings (id, project_asset_account_id, blockchain_id, chain_asset_id, direction,
					    amount, raw_amount, role, source_type, audit_event_id, created_by, effective_at)
					SELECT gen_random_uuid(), account.id, account.blockchain_id, account.chain_asset_id, 'credit', 0.01, '0.01',
					       'adjustment', 'operator_adjustment', audit.id, 'operator@example.test', now()
					  FROM audit, project_asset_accounts AS account WHERE account.chain_asset_id = ?`, f.assetID).Error; err != nil {
					t.Errorf("writer %d: %v", writer, err)
					return
				}
			}
		}()
	}
	wait.Wait()
	// One BTC the fixture posted, and fifty postings of 0.01.
	if got := f.scalar(t, `
		SELECT trim_scale(balance.posted)::text || '/' || trim_scale(sum(CASE posting.direction WHEN 'credit'
		       THEN posting.amount ELSE -posting.amount END))::text
		  FROM project_asset_accounts AS account
		  JOIN project_asset_account_balances AS balance ON balance.project_asset_account_id = account.id
		  JOIN project_asset_postings AS posting ON posting.project_asset_account_id = account.id
		 WHERE account.chain_asset_id = ?
		 GROUP BY balance.posted`, f.assetID); got != "1.5/1.5" {
		t.Fatalf("the kept total / the postings' sum = %s, want 1.5/1.5", got)
	}
}
