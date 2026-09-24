package repositories_test

import (
	"context"
	"testing"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const floorTreasuryAddress = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"

func seedTreasuryFloorNetwork(t *testing.T, db *gorm.DB, namespace, reference string, decimals int) outboundAssetFixture {
	t.Helper()
	coinID, chainID, networkID := uuid.New(), uuid.New(), uuid.New()
	suffix := networkID.String()[:8]
	for _, statement := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO coins (id, code, name, symbol, is_active) VALUES (?, ?, 'Native', 'NAT', true)`,
			[]any{coinID, namespace + "-coin-" + suffix}},
		{`INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active) VALUES (?, ?, ?, 'NAT', ?, true)`,
			[]any{chainID, namespace + "-" + suffix, namespace, coinID}},
		{`INSERT INTO blockchains (id, chain_id, name, symbol, network) VALUES (?, ?, ?, 'NAT', 'testnet')`,
			[]any{networkID, chainID, namespace + " floor test"}},
	} {
		if err := db.Exec(statement.sql, statement.args...).Error; err != nil {
			t.Fatalf("seed the %s network: %v", namespace, err)
		}
	}
	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: networkID, Namespace: namespace, Reference: reference,
		NativeDecimals: decimals, RequiredConfirmations: 1,
		ProvisioningReason: "treasury floor test", VerificationSource: "test",
	}}, "treasury-floor-test"); err != nil {
		t.Fatalf("provision the %s network: %v", namespace, err)
	}
	fixture := outboundAssetFixture{BlockchainID: networkID}
	if err := db.Raw(`SELECT id FROM chain_assets WHERE blockchain_id = ? AND standard = 'native'`,
		networkID).Row().Scan(&fixture.NativeAssetID); err != nil {
		t.Fatalf("load the native asset: %v", err)
	}
	return fixture
}

func (fixture outboundAssetFixture) credit(t *testing.T, db *gorm.DB, assetID uuid.UUID, amount string) {
	t.Helper()
	creditOutboundAccount(t, db, createOutboundAccount(t, db, fixture, assetID),
		testutil.MustParseExactAmount(amount))
}

// Read as the API reads it in production.
func runtimeBalances(t *testing.T, db *gorm.DB, networkID uuid.UUID) map[uuid.UUID]repositories.ExternalProjectBalanceRecord {
	t.Helper()
	byAsset := make(map[uuid.UUID]repositories.ExternalProjectBalanceRecord)
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := repositories.NewSQLExternalAPIStore(runtime, []uuid.UUID{networkID}, nil, nil)
		if err != nil {
			t.Fatalf("build the store: %v", err)
		}
		records, err := store.GetProjectBalances(context.Background(), networkID)
		if err != nil {
			t.Fatalf("read the balances: %v", err)
		}
		for _, record := range records {
			byAsset[record.ChainAssetID] = record
		}
	})
	return byAsset
}

func requireBalance(t *testing.T, record repositories.ExternalProjectBalanceRecord, confirmed, available string, spendable bool) {
	t.Helper()
	if record.Confirmed.String() != confirmed || record.Available.String() != available || record.Spendable != spendable {
		t.Fatalf("confirmed/available/spendable = %s/%s/%t, want %s/%s/%t",
			record.Confirmed.String(), record.Available.String(), record.Spendable, confirmed, available, spendable)
	}
}

func observeTreasuryReserve(t *testing.T, db *gorm.DB, networkID uuid.UUID, ownerCount int64) {
	t.Helper()
	observeReserve(t, db, networkID, floorTreasuryAddress, ownerCount)
}

func observeReserve(t *testing.T, db *gorm.DB, networkID uuid.UUID, address string, ownerCount int64) {
	t.Helper()
	if err := db.Exec(`
		INSERT INTO xrpl_account_reserves (
			blockchain_id, account_address, xrp_balance_drops, owner_count,
			reserve_base_drops, reserve_increment_drops, observed_ledger, observed_at
		) VALUES (?, ?, 100000000, ?, 10000000, 2000000, 900, now())
		ON CONFLICT (blockchain_id, account_address) DO UPDATE
		   SET owner_count = EXCLUDED.owner_count, observed_ledger = xrpl_account_reserves.observed_ledger + 1`,
		networkID, address, ownerCount).Error; err != nil {
		t.Fatalf("observe the reserve of %s: %v", address, err)
	}
}

// The treasury's account reserve is XRP no payout can ever take; unobserved, it could be all of it.
func TestAvailableXRPLeavesOutTheTreasurysAccountReserve(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedTreasuryFloorNetwork(t, db, "xrpl", "1", 6)
	if err := db.Exec(`
		INSERT INTO chain_signer_bindings (
			blockchain_id, signer_profile, derivation_scheme, coin_type,
			main_address, main_derivation_path, activated_at, created_by, change_reason
		) VALUES (?, 'local', 'xrpl', 144, ?, 'm/44h/144h/0h/0/0', now(), 'test', 'fixture')`,
		fixture.BlockchainID, floorTreasuryAddress).Error; err != nil {
		t.Fatalf("bind the treasury: %v", err)
	}
	fixture.credit(t, db, fixture.NativeAssetID, "100")

	requireBalance(t, runtimeBalances(t, db, fixture.BlockchainID)[fixture.NativeAssetID], "100", "0", false)

	// Another account's reserve says nothing about the treasury's.
	observeReserve(t, db, fixture.BlockchainID, "rPT1Sjq2YGrBMTttX4GZHjKu9dyfzbpAYe", 0)
	requireBalance(t, runtimeBalances(t, db, fixture.BlockchainID)[fixture.NativeAssetID], "100", "0", false)

	// Base 10 XRP and one owned object at 2 XRP.
	observeTreasuryReserve(t, db, fixture.BlockchainID, 1)
	requireBalance(t, runtimeBalances(t, db, fixture.BlockchainID)[fixture.NativeAssetID], "100", "88", true)

	// 10 + 45 * 2 = 100: nothing above the reserve is still something.
	observeTreasuryReserve(t, db, fixture.BlockchainID, 45)
	requireBalance(t, runtimeBalances(t, db, fixture.BlockchainID)[fixture.NativeAssetID], "100", "0", true)

	observeTreasuryReserve(t, db, fixture.BlockchainID, 46)
	requireBalance(t, runtimeBalances(t, db, fixture.BlockchainID)[fixture.NativeAssetID], "100", "0", false)
}

// The treasury may never fall below its rent-exempt minimum, token payouts included, so SOL shows it kept.
func TestAvailableSOLLeavesOutTheTreasurysRentExemptMinimum(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedTreasuryFloorNetwork(t, db, "solana", "EtWTRABZaYq6iMfeYKouRu166VU2xqa1", 9)
	fixture.credit(t, db, fixture.NativeAssetID, "1")

	tokenDecimals := 6
	tokenID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.CanonicalAsset{
		ID: tokenID, CoinID: nativeCoinOf(t, db, fixture.BlockchainID), BlockchainID: fixture.BlockchainID,
		AssetKey: "solana:spl:EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v", Standard: models.AssetStandardSolanaSPL,
		AmountModel: ledger.AmountModelAtomicInteger, Decimals: &tokenDecimals,
		Identity:           datatypes.JSON([]byte(`{"mint":"EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"}`)),
		RegisteredRevision: 1,
	}).Error; err != nil {
		t.Fatalf("seed a token: %v", err)
	}
	fixture.credit(t, db, tokenID, "5")

	balances := runtimeBalances(t, db, fixture.BlockchainID)
	requireBalance(t, balances[fixture.NativeAssetID], "1", "0.99910912", true)
	// A token is not the treasury's SOL.
	requireBalance(t, balances[tokenID], "5", "5", true)
}

func TestAvailableSOLBelowTheRentExemptMinimumIsNothing(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedTreasuryFloorNetwork(t, db, "solana", "EtWTRABZaYq6iMfeYKouRu166VU2xqa1", 9)
	fixture.credit(t, db, fixture.NativeAssetID, "0.00089087")
	requireBalance(t, runtimeBalances(t, db, fixture.BlockchainID)[fixture.NativeAssetID], "0.00089087", "0", false)
}

func nativeCoinOf(t *testing.T, db *gorm.DB, networkID uuid.UUID) uuid.UUID {
	t.Helper()
	var coinID uuid.UUID
	if err := db.Raw(`
		SELECT chain.native_coin_id FROM chains AS chain
		  JOIN blockchains AS network ON network.chain_id = chain.id
		 WHERE network.id = ?`, networkID).Row().Scan(&coinID); err != nil {
		t.Fatalf("load the native coin: %v", err)
	}
	return coinID
}
