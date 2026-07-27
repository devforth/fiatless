package repositories_test

import (
	"testing"
	"time"

	"fiatless/internal/ledger"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
)

func TestExternalAPIWalletBalancesIncludeOnlyActiveSweepFeeHolds(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	store := newExternalStore(t, db, fixture.BlockchainID)
	walletID := seedBalanceWallet(
		t, db, defaultExternalProjectID, fixture.BlockchainID, fixture.NativeAssetID,
	)
	account := createOutboundAccount(t, db, fixture, fixture.NativeAssetID)
	creditOutboundAccount(t, db, account, ledger.MustParseExactAmount("10"))

	// Migration tests prove the real union view and reservation lifecycle. This
	// isolated replacement keeps this package-boundary test about the Go query
	// contract: all active hold kinds are consumed, while terminal provenance is
	// absent from the active projection.
	if err := db.Exec("DROP VIEW active_project_asset_holds").Error; err != nil {
		t.Fatalf("replace active hold projection: %v", err)
	}
	if err := db.Exec(`
		CREATE TABLE test_sweep_fee_hold_contract (
			id UUID PRIMARY KEY,
			evm_sweep_item_id UUID NOT NULL,
			project_asset_account_id UUID NOT NULL,
			project_id UUID NOT NULL,
			blockchain_id UUID NOT NULL,
			chain_asset_id UUID NOT NULL,
			amount NUMERIC NOT NULL,
			raw_amount TEXT NOT NULL,
			status TEXT NOT NULL,
			created_at TIMESTAMPTZ NOT NULL
		);
		CREATE VIEW active_project_asset_holds AS
		SELECT project_asset_account_id,
		       project_id,
		       blockchain_id,
		       chain_asset_id,
		       amount,
		       raw_amount,
		       'evm_sweep_fee'::text AS hold_kind,
		       id AS hold_id,
		       evm_sweep_item_id AS owner_id,
		       created_at
		  FROM test_sweep_fee_hold_contract
		 WHERE status = 'active'
	`).Error; err != nil {
		t.Fatalf("install active sweep hold query contract: %v", err)
	}
	now := time.Now().UTC()
	for _, hold := range []struct {
		amount string
		status string
	}{
		{amount: "3", status: "active"},
		{amount: "4", status: "released"},
	} {
		if err := db.Exec(`
			INSERT INTO test_sweep_fee_hold_contract (
				id, evm_sweep_item_id, project_asset_account_id,
				project_id, blockchain_id, chain_asset_id,
				amount, raw_amount, status, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?::numeric, ?, ?, ?)
		`, uuid.New(), uuid.New(), account.ID, defaultExternalProjectID,
			fixture.BlockchainID, fixture.NativeAssetID,
			hold.amount, hold.amount, hold.status, now).Error; err != nil {
			t.Fatalf("seed %s sweep hold: %v", hold.status, err)
		}
	}
	var activeHolds []struct {
		HoldKind string `gorm:"column:hold_kind"`
		Amount   string `gorm:"column:amount"`
	}
	if err := db.Raw(`
		SELECT hold_kind, amount::text AS amount
		  FROM active_project_asset_holds
		 ORDER BY hold_id
	`).Scan(&activeHolds).Error; err != nil {
		t.Fatalf("inspect active sweep hold contract: %v", err)
	}
	if len(activeHolds) != 1 ||
		activeHolds[0].HoldKind != "evm_sweep_fee" ||
		activeHolds[0].Amount != "3" {
		t.Fatalf("active sweep hold projection = %#v, want evm_sweep_fee/3", activeHolds)
	}

	records, err := store.GetDepositWalletBalances(
		t.Context(), defaultExternalProjectID, walletID,
	)
	if err != nil {
		t.Fatalf("read wallet balance with sweep holds: %v", err)
	}
	if len(records) != 1 {
		t.Fatalf("wallet balance rows = %#v, want one native asset", records)
	}
	got := records[0]
	if got.NetworkID != fixture.BlockchainID || got.ChainAssetID != fixture.NativeAssetID ||
		got.Confirmed.String() != "10" || got.Held.String() != "3" ||
		got.Available.String() != "7" || !got.Spendable {
		t.Fatalf("wallet balance = %#v, want confirmed/held/available 10/3/7", got)
	}
}
