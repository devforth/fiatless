package evmsweep_test

import (
	"context"
	"net/http"
	"testing"

	"fiatless/internal/evmsweep"
	"fiatless/internal/routes"
	"fiatless/internal/routes/sweeps"

	"github.com/google/uuid"
)

// Observed on Nile: "Sweep now" planned nothing while 100 TRX sat confirmed at a wallet skipped as its deposit pended.
func TestSweepNowPlansAWalletWhoseDepositConfirmedAfterItWasSkipped(t *testing.T) {
	t.Parallel()
	fixture, deposit, confirm := evmsweep.NewPendingDepositConsoleFixture(t)
	router := routes.NewRouter()
	sweeps.NewHandler(fixture.DB, map[uuid.UUID]sweeps.SessionOpener{fixture.NetworkID: fixture.Worker}, nil).
		Register(router)
	h := &consoleSweepHarness{ConsoleSweepFixture: fixture, router: router}
	ctx := context.Background()
	// The wallet's item in the newest session, as status/skip reason, or "" when that session did not enrol it.
	item := func() string {
		t.Helper()
		var got string
		if err := fixture.DB.Raw(`
			SELECT COALESCE((
			    SELECT item.status || COALESCE('/' || item.skip_reason_code, '')
			      FROM evm_sweep_items AS item
			     WHERE item.deposit_wallet_id = ? AND item.session_id = (
			           SELECT id FROM evm_sweep_sessions WHERE blockchain_id = ? AND chain_asset_id = ?
			            ORDER BY created_at DESC, id DESC LIMIT 1)), '')`,
			fixture.DepositID, fixture.NetworkID, fixture.NativeAsset).Scan(&got).Error; err != nil {
			t.Fatal(err)
		}
		return got
	}
	planAndReserve := func() {
		t.Helper()
		if err := fixture.Worker.PlanNext(ctx); err != nil {
			t.Fatalf("plan: %v", err)
		}
		if err := fixture.Worker.ReserveNext(ctx); err != nil {
			t.Fatalf("reserve: %v", err)
		}
	}

	deposit("100")
	if status, body := h.openNow(t); status != http.StatusOK {
		t.Fatalf("Sweep now with the deposit pending = %d %v", status, body)
	}
	planAndReserve()
	if got := item(); got != "skipped/zero_balance" {
		t.Fatalf("premise: with its deposit pending the wallet is %q, want skipped/zero_balance", got)
	}

	confirm()
	status, body := h.openNow(t)
	if status != http.StatusOK || len(sessionIDs(t, body)) != 1 {
		t.Fatalf("Sweep now after the deposit confirmed = %d %v, want the one session it opened", status, body)
	}
	if err := fixture.Worker.PlanNext(ctx); err != nil {
		t.Fatalf("plan: %v", err)
	}
	if got := item(); got != "queued" {
		t.Fatalf("the session Sweep now opened left the wallet %q with 100 TRX confirmed, want it planned", got)
	}
	if err := fixture.Worker.ReserveNext(ctx); err != nil {
		t.Fatalf("reserve: %v", err)
	}
	if got := item(); got != "reserved" {
		t.Fatalf("the planned wallet is %q, want its sweep reserved", got)
	}
}
