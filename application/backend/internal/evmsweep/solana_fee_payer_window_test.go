package evmsweep

import (
	"bytes"
	"context"
	"fmt"
	"math/big"
	"testing"
	"time"

	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
)

// A customer's deposit address holding 25 of the token, enrolled before the session's cutoff.
func (f *solanaSweepFixture) tokenDepositWallet(t *testing.T, depositID uuid.UUID, index int) {
	t.Helper()
	key := newSolanaSweepKey(t)
	walletID := uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO wallets (id, address, meta_id, "index", derivation_path, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, now(), now())`, walletID, key.address, f.metaID, index, fmt.Sprintf("m/44'/501'/0'/0/%d", index))
	testutil.MustExec(t, f.db, `
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id, requested_address_type, actual_address_type, address, status,
			history_sync_status, history_sync_completed_at, max_attempts, next_attempt_at, requested_by, completed_at,
			created_at, updated_at
		) VALUES (?, ?, ?, ?, 'solana_base58', 'solana_base58', ?, 'active', 'completed',
			now() - interval '2 minutes', 10, NULL, 'window-test', now() - interval '2 minutes',
			now() - interval '3 minutes', now() - interval '2 minutes')`,
		depositID, f.blockchainID, walletID, "window-"+depositID.String(), key.address)
	testutil.MustExec(t, f.db, `
		INSERT INTO deposit_wallet_requested_assets (deposit_wallet_id, blockchain_id, chain_asset_id,
			allowlist_revision, created_at)
		VALUES (?, ?, ?, 1, now() - interval '3 minutes')`, depositID, f.blockchainID, f.tokenAsset)
	f.creditWallet(t, walletID, key.address, f.tokenAsset, "25")
	f.node.splBalance[key.address+"|"+solanaSweepFixtureMint] = big.NewInt(25_000_000)
	f.resolver.keys[key.address] = key
}

func (f *solanaSweepFixture) openSession(t *testing.T, asset uuid.UUID) uuid.UUID {
	t.Helper()
	return uuid.MustParse(f.text(t, `SELECT id::text FROM evm_sweep_sessions
		WHERE blockchain_id = ? AND chain_asset_id = ? AND completed_at IS NULL`, f.blockchainID, asset))
}

func (f *solanaSweepFixture) planEverySession(t *testing.T) {
	t.Helper()
	for attempt := 0; attempt < 8; attempt++ {
		lease, err := f.store.ClaimPlanningForNetworks(context.Background(), "window-planner", time.Minute,
			[]uuid.UUID{f.blockchainID})
		if err != nil || lease == nil {
			return
		}
		if _, err := f.store.AdvancePlanningPage(context.Background(), *lease, 50); err != nil {
			t.Fatalf("advance planning: %v", err)
		}
	}
}

func (f *solanaSweepFixture) reservedSweeps(t *testing.T, asset uuid.UUID) int64 {
	t.Helper()
	return f.scalar(t, `SELECT count(*) FROM evm_sweep_items WHERE chain_asset_id = ? AND status = 'reserved'`, asset)
}

// SOLANA-AF1: the reserve window holds the 50 lowest items, and a token whose first sweep the treasury cannot fund
// filled it, so the native sweep the treasury could pay starved. The held token sits the pass out instead; it is
// asked again each pass and sweeps once the treasury is funded.
func TestAHeldSolanaTokenCannotCrowdThePayableSweepsOutOfTheWindow(t *testing.T) {
	f := newSolanaSweepFixture(t, models.AssetStandardNative, false)
	ctx := context.Background()
	if err := f.worker.QueueSessions(ctx); err != nil {
		t.Fatalf("queue sessions: %v", err)
	}
	nativeItem := uuid.NewSHA1(f.openSession(t, f.nativeAsset), f.depositID[:])
	tokenSession := f.openSession(t, f.tokenAsset)
	for index, enrolled := 10, 0; enrolled < sweepReservationCandidateWindow; {
		deposit := uuid.New()
		if item := uuid.NewSHA1(tokenSession, deposit[:]); bytes.Compare(item[:], nativeItem[:]) < 0 {
			f.tokenDepositWallet(t, deposit, index)
			index, enrolled = index+1, enrolled+1
		}
	}
	f.planEverySession(t)
	if got := f.text(t, `SELECT (SELECT count(*) FROM evm_sweep_items
			WHERE chain_asset_id = ? AND status = 'queued' AND id < ?) || '/' ||
		(SELECT status FROM evm_sweep_items WHERE id = ?)`, f.tokenAsset, nativeItem, nativeItem); got != "50/queued" {
		t.Fatalf("token items below the native one / native item = %s, want 50/queued: the window is not crowded", got)
	}

	// Enough for a native sweep's fee, short of the token account's rent.
	f.fundTreasury(nil, solanaRentFloor+solanaConsolidationFee)
	if err := f.worker.ReserveNext(ctx); err != nil {
		t.Fatalf("reserve: %v", err)
	}
	if native, token := f.reservedSweeps(t, f.nativeAsset), f.reservedSweeps(t, f.tokenAsset); native != 1 || token != 0 {
		t.Fatalf("%d native and %d token sweeps reserved, want the native one past the held token's 50", native, token)
	}

	f.fundTreasury(nil, 10_000_000_000)
	if err := f.worker.ReserveNext(ctx); err != nil {
		t.Fatalf("reserve once funded: %v", err)
	}
	if got := f.reservedSweeps(t, f.tokenAsset); got != 1 {
		t.Fatalf("%d token sweeps reserved once the treasury can pay the rent, want 1", got)
	}
}

// Attacker-sized: 100,000 queued items of the held token, every one before the payable sweep in the window's order,
// on statistics from before they arrived. The pass that leaves the token out still reaches the payable sweep at once.
func TestAHeldSolanaTokenStormStillLetsThePassReachAPayableSweep(t *testing.T) {
	if testing.Short() {
		t.Skip("seeds 100,000 sweep items")
	}
	const storm = 100_000
	f := newSolanaSweepFixture(t, models.AssetStandardNative, false)
	ctx := context.Background()
	if err := f.worker.QueueSessions(ctx); err != nil {
		t.Fatalf("queue sessions: %v", err)
	}
	tokenSession := f.openSession(t, f.tokenAsset)
	f.planEverySession(t)
	// The items' statistics are a young network's; the wallets' are fresh, so the seed's key checks stay by key.
	testutil.MustExec(t, f.db, `ANALYZE evm_sweep_items`)
	testutil.MustExec(t, f.db, `ALTER TABLE evm_sweep_items SET (autovacuum_enabled = false)`)
	// Base58 addresses unique by i, and ids below any the planner derives.
	testutil.MustExec(t, f.db, `
		INSERT INTO wallets (id, address, meta_id, "index", derivation_path, created_at, updated_at)
		SELECT md5('storm-wallet' || i)::uuid, 'Hd' || translate(lpad(i::text, 12, 'x'), '0', 'A') || repeat('z', 30),
		       ?, 1000 + i, 'm/44''/501''/0''/0/' || (1000 + i), now(), now()
		  FROM generate_series(1, ?) AS i`, f.metaID, storm)
	testutil.MustExec(t, f.db, `
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id, requested_address_type, actual_address_type, address, status,
			history_sync_status, history_sync_completed_at, max_attempts, next_attempt_at, requested_by, completed_at,
			created_at, updated_at)
		SELECT md5('storm-deposit' || i)::uuid, ?, md5('storm-wallet' || i)::uuid, 'storm-' || i, 'solana_base58',
		       'solana_base58', 'Hd' || translate(lpad(i::text, 12, 'x'), '0', 'A') || repeat('z', 30), 'active',
		       'completed', now(), 10, NULL, 'storm-test', now(), now(), now()
		  FROM generate_series(1, ?) AS i`, f.blockchainID, storm)
	testutil.MustExec(t, f.db, `ANALYZE wallets, deposit_wallets`)
	// Queued and holding nothing, so consistent: the session-wide checks run per row would read the session per row.
	testutil.MustExec(t, f.db, `ALTER TABLE evm_sweep_items DISABLE TRIGGER USER`)
	testutil.MustExec(t, f.db, `
		INSERT INTO evm_sweep_items (
			id, session_id, blockchain_id, chain_asset_id, deposit_wallet_id, source_address, derivation_path, status,
			created_at, updated_at)
		SELECT ('00000000-0000-4000-8000-' || lpad(to_hex(i), 12, '0'))::uuid, ?, ?, ?, md5('storm-deposit' || i)::uuid,
		       'Hd' || translate(lpad(i::text, 12, 'x'), '0', 'A') || repeat('z', 30), 'm/44''/501''/0''/0/' || (1000 + i),
		       'queued', now(), now()
		  FROM generate_series(1, ?) AS i`, tokenSession, f.blockchainID, f.tokenAsset, storm)
	testutil.MustExec(t, f.db, `ALTER TABLE evm_sweep_items ENABLE TRIGGER USER`)

	f.fundTreasury(nil, solanaRentFloor+solanaConsolidationFee)
	started := time.Now()
	if err := f.worker.ReserveNext(ctx); err != nil {
		t.Fatalf("reserve: %v", err)
	}
	elapsed := time.Since(started)
	t.Logf("past %d held token items, the pass reserved the payable sweep in %s", storm, elapsed)
	if native := f.reservedSweeps(t, f.nativeAsset); native != 1 {
		t.Fatalf("%d native sweeps reserved past %d held token items, want 1", native, storm)
	}
	if budget := accountSweepNodeTimeout; elapsed > budget {
		t.Fatalf("the pass took %s past %d held token items, over its %s budget", elapsed, storm, budget)
	}
}
