package evmsweep

import (
	"context"
	"math/big"
	"testing"
	"time"

	"fiatless/internal/depositrecon"
	"fiatless/internal/sweeps"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
)

// The wallet's newest item for the native asset as status[/reason], or "" when it has none.
func (f *tronSweepFixture) newestItem(t *testing.T, depositID uuid.UUID) string {
	t.Helper()
	return f.text(t, `
		SELECT COALESCE((SELECT status || COALESCE('/' || skip_reason_code, '') FROM evm_sweep_items
		  WHERE deposit_wallet_id = ? AND chain_asset_id = ? ORDER BY created_at DESC LIMIT 1), '')`,
		depositID, f.nativeAsset)
}

// One session: opened, planned, and its queued items given verdict as reservation would, then completed.
func (f *tronSweepFixture) holdSession(t *testing.T, verdict string) {
	t.Helper()
	ctx := context.Background()
	if err := f.worker.QueueSessions(ctx); err != nil {
		t.Fatalf("queue: %v", err)
	}
	if err := f.worker.PlanNext(ctx); err != nil {
		t.Fatalf("plan: %v", err)
	}
	testutil.MustExec(t, f.db, `
		UPDATE evm_sweep_items SET status = 'skipped', skip_reason_code = ?, updated_at = clock_timestamp()
		 WHERE blockchain_id = ? AND status = 'queued'`, verdict, f.blockchainID)
	if _, err := f.store.CompleteFinishedSessions(ctx, []uuid.UUID{f.blockchainID}); err != nil {
		t.Fatal(err)
	}
}

// R27-SCALE-RESERVE: a balance skip holds its wallet from when it was made, for as long as the wallet had been still
// then, between the quiet period and a week of them: an idle wallet is read rarely, freshly paid money soon.
func TestABalanceSkipHoldsAWalletAsLongAsItHadBeenStill(t *testing.T) {
	f := newTronSweepFixture(t)
	f.seedTronWallets(t, 1, 1)
	idle := uuid.MustParse(f.text(t, `SELECT md5('scale-deposit1')::uuid::text`))
	f.store.balanceSkipQuietPeriod = time.Second
	f.holdSession(t, "zero_balance")
	if f.newestItem(t, f.depositID) != "skipped/zero_balance" || f.newestItem(t, idle) != "skipped/zero_balance" {
		t.Fatalf("premise: the first session skipped %q and %q", f.newestItem(t, f.depositID), f.newestItem(t, idle))
	}
	// The paid wallet's hold: the quiet period, or as long as its deposit had been still at the skip.
	wait := time.Duration(f.scalar(t, `
		SELECT ceil(1000 * EXTRACT(EPOCH FROM GREATEST(interval '1 second', item.updated_at - (
		       SELECT max(created_at) FROM chain_effects WHERE wallet_id = ? AND chain_asset_id = ?))))::bigint
		  FROM evm_sweep_items AS item WHERE item.deposit_wallet_id = ?`,
		f.depositRowID, f.nativeAsset, f.depositID)) * time.Millisecond
	if wait > time.Minute {
		t.Fatalf("premise: the paid wallet's hold is %s, not shorter than the idle wallet's three minutes", wait)
	}
	time.Sleep(wait + 200*time.Millisecond)
	f.holdSession(t, "zero_balance")
	if f.scalar(t, `SELECT count(*) FROM evm_sweep_items WHERE deposit_wallet_id = ?`, f.depositID) != 2 {
		t.Fatalf("the paid wallet was not planned again %s after its skip", wait)
	}
	if got := f.scalar(t, `SELECT count(*) FROM evm_sweep_items WHERE deposit_wallet_id = ?`, idle); got != 1 {
		t.Fatalf("the wallet idle for three minutes was planned again %s after its skip, past a 1 s quiet period", wait)
	}

	// At most a week of quiet periods: 168 ms of a 1 ms one, however long the wallet had been still.
	f.store.balanceSkipQuietPeriod = time.Millisecond
	time.Sleep(300 * time.Millisecond)
	f.holdSession(t, "zero_balance")
	if got := f.scalar(t, `SELECT count(*) FROM evm_sweep_items WHERE deposit_wallet_id = ?`, idle); got != 2 {
		t.Fatal("the idle wallet was still held after a week of quiet periods")
	}
}

// A skip holds from when it was made, not from when its session enrolled the wallet: in a session longer than the
// quiet period every early skip had lapsed before the session ended, and the next one enrolled every wallet again. A
// treasury that cannot receive holds for the quiet period alone, however long the wallet had been still.
func TestASkipHoldsFromWhenItWasMadeNotFromItsEnrolment(t *testing.T) {
	f := newTronSweepFixture(t)
	f.seedTronWallets(t, 1, 1)
	idle := uuid.MustParse(f.text(t, `SELECT md5('scale-deposit1')::uuid::text`))
	f.store.balanceSkipQuietPeriod = 3 * time.Second
	ctx := context.Background()
	if err := f.worker.QueueSessions(ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.worker.PlanNext(ctx); err != nil {
		t.Fatal(err)
	}
	time.Sleep(3500 * time.Millisecond)
	testutil.MustExec(t, f.db, `
		UPDATE evm_sweep_items SET status = 'skipped', skip_reason_code = ?, updated_at = clock_timestamp()
		 WHERE blockchain_id = ? AND status = 'queued'`, sweeps.XRPLTreasuryUnfunded, f.blockchainID)
	if _, err := f.store.CompleteFinishedSessions(ctx, []uuid.UUID{f.blockchainID}); err != nil {
		t.Fatal(err)
	}
	f.holdSession(t, "zero_balance")
	for _, wallet := range []uuid.UUID{f.depositID, idle} {
		if got := f.newestItem(t, wallet); got != "skipped/"+sweeps.XRPLTreasuryUnfunded {
			t.Fatalf("a wallet skipped a moment ago was planned again (%s): its hold ran from its enrolment", got)
		}
	}
	time.Sleep(3200 * time.Millisecond)
	f.holdSession(t, "zero_balance")
	if got := f.scalar(t, `SELECT count(*) FROM evm_sweep_items WHERE deposit_wallet_id = ?`, idle); got != 2 {
		t.Fatal("a wallet the treasury held was not planned again a quiet period after its skip")
	}
}

// A skip made under another sweep policy holds nothing: a changed minimum plans every wallet it held.
func TestAChangedSweepPolicyPlansEveryWalletASkipHeld(t *testing.T) {
	t.Parallel()
	f := newTronSweepFixture(t)
	f.holdSession(t, "below_threshold")
	f.holdSession(t, "below_threshold")
	if got := f.scalar(t, `SELECT count(*) FROM evm_sweep_items WHERE deposit_wallet_id = ?`, f.depositID); got != 1 {
		t.Fatalf("premise: under one policy the skip held the wallet, but it has %d items", got)
	}
	changed, err := NewPolicySet([]AssetPolicy{{
		Namespace: TronProfile.Namespace, Reference: tronSweepFixtureReference,
		AssetKey: "native", MinimumSweepAmount: "0.000002", RetainAmount: "0",
	}})
	if err != nil {
		t.Fatal(err)
	}
	f.store.policies = changed
	f.holdSession(t, "below_threshold")
	if got := f.scalar(t, `SELECT count(*) FROM evm_sweep_items WHERE deposit_wallet_id = ?`, f.depositID); got != 2 {
		t.Fatal("a session under a changed minimum left out the wallet a skip under the old one held")
	}
}

// A credited gap and an accepted arrival move the wallet's confirmed balance with no new effect: either one plans the
// held wallet at the next session instead of at the end of its hold.
func TestACreditedGapOrAcceptedArrivalPlansAHeldWallet(t *testing.T) {
	t.Parallel()
	for name, move := range map[string]func(*testing.T, *tronSweepFixture){
		"credited gap": func(t *testing.T, f *tronSweepFixture) {
			// 10 decoded; the node holds 20.
			f.reconcilePair(t, 1, func(address string, native bool) *big.Int {
				if native && address == f.deposit.Address() {
					return big.NewInt(20_000_000)
				}
				return new(big.Int)
			})
			incident, delta := f.openGap(t, f.nativeAsset, depositrecon.KindDepositGap)
			f.creditGap(t, incident, delta)
		},
		"accepted arrival": func(t *testing.T, f *tronSweepFixture) {
			audit := uuid.New()
			testutil.MustExec(t, f.db, `
				INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, occurred_at)
				VALUES (?, 'admin_user', 'operator:test', 'unrequested_arrival.accepted', 'deposit_wallet', ?, clock_timestamp())`,
				audit, f.depositID.String())
			testutil.MustExec(t, f.db, `
				INSERT INTO unrequested_arrival_incidents (blockchain_id, deposit_wallet_id, chain_asset_id, amount, status,
					detected_at, last_seen_at, closed_at, decided_by, decision_reason, audit_event_id)
				VALUES (?, ?, ?, 5, 'accepted', clock_timestamp(), clock_timestamp(), clock_timestamp(),
					'operator:test', 'a payment for the invoice', ?)`, f.blockchainID, f.depositID, f.nativeAsset, audit)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newTronSweepFixture(t)
			f.holdSession(t, "zero_balance")
			f.holdSession(t, "zero_balance")
			if got := f.scalar(t, `SELECT count(*) FROM evm_sweep_items WHERE deposit_wallet_id = ?`, f.depositID); got != 1 {
				t.Fatalf("premise: the skip held the wallet, but it has %d items", got)
			}
			move(t, f)
			f.holdSession(t, "zero_balance")
			if got := f.scalar(t, `SELECT count(*) FROM evm_sweep_items WHERE deposit_wallet_id = ?`, f.depositID); got != 2 {
				t.Fatalf("the session after the %s left out the wallet its skip held", name)
			}
		})
	}
}
