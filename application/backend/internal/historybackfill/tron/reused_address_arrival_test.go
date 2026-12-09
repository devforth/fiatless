package tron

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	chaintron "github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	"github.com/devforth/fiatless/application/backend/internal/confirmationworker"
	"github.com/devforth/fiatless/application/backend/internal/depositrecon"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The money attacker's final-fix probe, kept: a USDT-only wallet on an address with a TRX life before this install
// allocated it (a reused seed, as nile2's). 10 TRX in at block 800 and 8 out at 850 below the floor 1000 open an
// incident for 10; accepting it credits the 1.999 still there, never the 10.
func TestAReusedAddressAcceptsOnlyTheTRXItStillHolds(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID, nativeID, tokenID := seedTronNetworkWithToken(t, db, usdtContract)
	testutil.MustExec(t, db, `
		INSERT INTO chain_runtime_identities (blockchain_id, namespace, reference, activated_at, created_by, change_reason)
		VALUES (?, 'tron', 'nile', clock_timestamp(), 'reused-address', 'runtime identity')`,
		networkID)
	walletID := seedTronWallet(t, db, networkID, tokenID)
	seedTronLiveCheckpoint(t, db, networkID)
	enrollTronWallet(t, db, networkID, walletID)

	in := transferObservation(otherAddress, walletAddress, "10000000")
	in.TxHash, in.BlockHash, in.BlockNumber = repeat("a1", 32), repeat("b1", 32), 800
	out := transferObservation(walletAddress, otherAddress, "8000000")
	out.TxHash, out.BlockHash, out.BlockNumber = repeat("a2", 32), repeat("b2", 32), 850
	usdt := usdtTransferObservation(t, otherAddress, walletAddress, 10_000_000)
	discovery := &stubDiscovery{trx: map[int][]int64{0: {850, 800}},
		token: map[string]map[int][]int64{usdtContract: {0: {950}}}}
	now := time.Now().UTC()
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chaintron.Observation]{
		800: {Position: 800, Hash: in.BlockHash, BlockTime: now, Observations: []chaintron.Observation{in}},
		850: {Position: 850, Hash: out.BlockHash, BlockTime: now, Observations: []chaintron.Observation{out}},
		950: {Position: 950, Hash: usdt.BlockHash, BlockTime: now, Observations: []chaintron.Observation{usdt}},
	}}
	worker := newTronTokenWorker(t, db, networkID, nativeID, tokenID, discovery, blocks)
	for cycle := 0; cycle < 6; cycle++ {
		if _, err := worker.RunOnce(context.Background()); err != nil {
			t.Fatalf("history cycle %d: %v", cycle, err)
		}
	}
	var history string
	if err := db.Raw(`SELECT history_sync_status || ' at ' || history_floor_position FROM deposit_wallets WHERE id = ?`,
		walletID).Row().Scan(&history); err != nil || history != "completed at 1000" {
		t.Fatalf("premise: history %q, %v; want completed at the floor 1000", history, err)
	}
	// The confirmation task, the reconciliation pass and the door, as the role they run as.
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		processor, err := confirmationworker.NewProcessor(runtime, "reused-address-confirmations")
		if err != nil {
			t.Fatal(err)
		}
		drain := func() {
			t.Helper()
			if _, err := confirmationworker.Drain(context.Background(), processor, networkID, chaintron.Stream,
				64); err != nil {
				t.Fatalf("drain the confirmations: %v", err)
			}
		}
		drain()
		if err := depositrecon.RaiseArrivals(context.Background(), runtime, networkID); err != nil {
			t.Fatal(err)
		}
		var incidentID uuid.UUID
		var amount, review string
		if err := runtime.Raw(`SELECT id, trim_scale(amount)::text,
		                              unrequested_arrival_review(deposit_wallet_id, chain_asset_id)
		                         FROM unrequested_arrival_incidents
			WHERE deposit_wallet_id = ? AND chain_asset_id = ? AND status = 'open'`, walletID, nativeID).
			Row().Scan(&incidentID, &amount, &review); err != nil || amount != "10" {
			t.Fatalf("the open TRX incident: %s, %v; want the 10 that arrived", amount, err)
		}
		resolved, decided, err := ops.ResolveArrival(context.Background(), runtime, ops.ResolveArrivalRequest{
			IncidentID: incidentID, Outcome: ops.ArrivalAccept, ExpectedAmount: amount, Review: review,
			Operator: "operator:alice", Reason: "the customer paid TRX to their address",
		})
		if err != nil || !decided || resolved.Amount != "1.999" || resolved.Transactions != 2 {
			t.Fatalf("accept = %+v, decided %t, %v; want 1.999 credited over the payment and the spend", resolved,
				decided, err)
		}
		drain()
	})
	var postings []string
	if err := db.Raw(`SELECT direction || ' ' || trim_scale(amount)::text FROM ledger_postings
		WHERE chain_asset_id = ? ORDER BY amount DESC`, nativeID).Scan(&postings).Error; err != nil {
		t.Fatal(err)
	}
	var ledgerNet, held string
	if err := db.Raw(`
		SELECT trim_scale(COALESCE(sum(CASE direction WHEN 'credit' THEN amount ELSE -amount END), 0))::text,
		       (SELECT trim_scale(sum(amount))::text FROM chain_effects WHERE address = ? AND chain_asset_id = ?)
		  FROM ledger_postings WHERE chain_asset_id = ?`, walletAddress, nativeID, nativeID).
		Row().Scan(&ledgerNet, &held); err != nil {
		t.Fatal(err)
	}
	if want := []string{"credit 10", "debit 8", "debit 0.001"}; !reflect.DeepEqual(postings, want) ||
		ledgerNet != "1.999" || held != "1.999" {
		t.Fatalf("TRX postings %q net %s with %s at the address; want %q, netting to what the address holds", postings,
			ledgerNet, held, want)
	}
}
