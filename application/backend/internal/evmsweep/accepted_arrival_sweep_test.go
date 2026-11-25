package evmsweep

import (
	"context"
	"math/big"
	"testing"

	"fiatless/internal/depositrecon"
	"fiatless/internal/ops"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// USDT accepted at the door for a TRX-only Tron address is swept from the next session.
func TestAnAcceptedArrivalIsSweptFromTheNextSession(t *testing.T) {
	t.Parallel()
	f := newTronTRC20SweepFixture(t)
	key := newTronSweepKey(t)
	walletID, depositID := uuid.New(), uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO wallets (id, address, meta_id, "index", derivation_path, created_at, updated_at)
		VALUES (?, ?, ?, 9, 'm/44''/195''/0''/0/9', now(), now())`, walletID, key.Address(), f.metaID)
	testutil.MustExec(t, f.db, `
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id, requested_address_type, actual_address_type, address, status,
			history_sync_status, history_sync_completed_at, max_attempts, next_attempt_at, requested_by, completed_at,
			created_at, updated_at
		) VALUES (?, ?, ?, ?, 'tron_base58check', 'tron_base58check', ?, 'active', 'completed',
			now() - interval '2 days', 10, NULL, 'accepted-arrival-test', now() - interval '2 days',
			now() - interval '3 days', now() - interval '2 days')`,
		depositID, f.blockchainID, walletID, "trx-only-"+depositID.String(), key.Address())
	testutil.MustExec(t, f.db, `
		INSERT INTO deposit_wallet_requested_assets (deposit_wallet_id, blockchain_id, chain_asset_id, allowlist_revision, created_at)
		VALUES (?, ?, ?, 1, now() - interval '3 days')`, depositID, f.blockchainID, f.nativeAsset)
	// A stranger's 50 USDT, confirmed with no wallet named: nobody requested it there.
	f.creditWallet(t, walletID, key.Address(), f.tokenAsset, "50")
	testutil.MustExec(t, f.db, `UPDATE chain_effects SET wallet_id = NULL WHERE address = ? AND chain_asset_id = ?`,
		key.Address(), f.tokenAsset)
	f.node.token[key.Address()] = big.NewInt(50_000_000)

	var incident uuid.UUID
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if err := runtime.Transaction(func(tx *gorm.DB) error {
			return depositrecon.FollowArrivals(tx, depositrecon.Pair{DepositWalletID: depositID, ChainAssetID: f.tokenAsset})
		}); err != nil {
			t.Fatalf("raise the arrival: %v", err)
		}
		if err := runtime.Raw(`SELECT id FROM unrequested_arrival_incidents WHERE deposit_wallet_id = ? AND status = 'open'`,
			depositID).Row().Scan(&incident); err != nil {
			t.Fatalf("premise: an open incident for the USDT: %v", err)
		}
		var review string
		if err := runtime.Raw(`SELECT unrequested_arrival_review(?, ?)`, depositID, f.tokenAsset).Row().
			Scan(&review); err != nil {
			t.Fatal(err)
		}
		accepted, decided, err := ops.ResolveArrival(t.Context(), runtime, ops.ResolveArrivalRequest{IncidentID: incident,
			Outcome: ops.ArrivalAccept, ExpectedAmount: "50", Review: review, Operator: "operator:alice",
			Reason: "USDT for a TRX invoice"})
		if err != nil || !decided || accepted.Amount != "50" {
			t.Fatalf("accept = %+v, decided %t, %v; want 50", accepted, decided, err)
		}
	})

	ctx := context.Background()
	for range 6 {
		f.advanceHead(t)
		_ = f.worker.QueueSessions(ctx)
		_ = f.worker.PlanNext(ctx)
		_ = f.worker.ReserveNext(ctx)
	}
	state := f.text(t, `SELECT COALESCE(string_agg(item.status || COALESCE('/' || item.skip_reason_code, ''), ','), 'no items')
		FROM evm_sweep_items AS item WHERE item.deposit_wallet_id = ? AND item.chain_asset_id = ?`, depositID, f.tokenAsset)
	// Queued or reserved: the treasury tops up one wallet at a time.
	if state != "queued" && state != "reserved" {
		t.Fatalf("the accepted token's sweep items for the TRX-only wallet: %s, want it enrolled and not skipped", state)
	}
}
