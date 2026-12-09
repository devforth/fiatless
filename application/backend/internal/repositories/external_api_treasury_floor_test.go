package repositories_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const floorTreasuryAddress = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"

// Each family's canonical live stream, by namespace.
var familyStreams = map[string]string{
	"tron": "live:tron:canonical:v1", "solana": "live:solana:canonical:v1",
	"bip122": "live:bitcoin:canonical:v1", "xrpl": "live:xrpl:canonical:v1",
}

// A provisioned network whose scanner is healthy: a payout of its balance would be admitted.
func seedTreasuryFloorNetwork(t *testing.T, db *gorm.DB, namespace, reference string, decimals int) outboundAssetFixture {
	t.Helper()
	coinID, chainID, networkID := uuid.New(), uuid.New(), uuid.New()
	suffix := networkID.String()[:8]
	for _, statement := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO coins (id, code, name, symbol) VALUES (?, ?, 'Native', 'NAT')`,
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
	seedHealthyCheckpoint(t, db, networkID, familyStreams[namespace])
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
func runtimeBalances(t *testing.T, db *gorm.DB, networkID uuid.UUID) map[uuid.UUID]repositories.ExternalLedgerBalanceRecord {
	t.Helper()
	byAsset := make(map[uuid.UUID]repositories.ExternalLedgerBalanceRecord)
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := repositories.NewSQLExternalAPIStore(runtime, []uuid.UUID{networkID}, nil, nil)
		if err != nil {
			t.Fatalf("build the store: %v", err)
		}
		records, err := store.GetLedgerBalances(context.Background(), networkID)
		if err != nil {
			t.Fatalf("read the balances: %v", err)
		}
		for _, record := range records {
			byAsset[record.ChainAssetID] = record
		}
	})
	return byAsset
}

func requireBalance(t *testing.T, record repositories.ExternalLedgerBalanceRecord, confirmed, available string, spendable bool) {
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

func seedXRPLFloorNetwork(t *testing.T, db *gorm.DB) outboundAssetFixture {
	t.Helper()
	fixture := seedTreasuryFloorNetwork(t, db, "xrpl", "1", 6)
	if err := db.Exec(`
		INSERT INTO chain_signer_bindings (
			blockchain_id, signer_profile, derivation_scheme, coin_type,
			main_address, main_derivation_path, activated_at, created_by, change_reason
		) VALUES (?, 'local', 'xrpl', 144, ?, 'm/44h/144h/0h/0/0', now(), 'test', 'fixture')`,
		fixture.BlockchainID, floorTreasuryAddress).Error; err != nil {
		t.Fatalf("bind the treasury: %v", err)
	}
	return fixture
}

// A deposit account at address and, unless state is "", one payment of 100 XRP into it at its own ledger, its
// transaction "confirmed" or still "detected" (not yet confirmed); "debited" pays 100 XRP out of it instead.
func seedXRPLDepositAccount(t *testing.T, db *gorm.DB, fixture outboundAssetFixture, address, state string) {
	t.Helper()
	walletID, depositID := uuid.New(), uuid.New()
	testutil.SeedCustodyRoot(t, db, uuid.New(), fixture.BlockchainID, floorTreasuryAddress)
	testutil.MustExec(t, db, `
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path, created_at, updated_at)
		SELECT ?, ?, meta.id, count(wallet.id) + 1, 'm/44h/144h/0h/0/' || (count(wallet.id) + 1), now(), now()
		  FROM wallet_meta AS meta LEFT JOIN wallets AS wallet ON wallet.meta_id = meta.id
		 WHERE meta.blockchain_id = ? GROUP BY meta.id`, walletID, address, fixture.BlockchainID)
	testutil.MustExec(t, db, `
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id, actual_address_type, address,
			status, history_sync_status, history_sync_completed_at, requested_by, created_at, updated_at
		) VALUES (?, ?, ?, ?, 'xrpl_classic', ?, 'active', 'completed', now(), 'test', now(), now())`, depositID, fixture.BlockchainID, walletID, "floor-"+address, address)
	if state == "" {
		return
	}
	finality, confirmations, drops := "provisional", 0, "100000000"
	if state == "debited" {
		state, drops = "confirmed", "-100000000"
	}
	if state == "confirmed" {
		finality, confirmations = "finalized", 1
	}
	var policyID uuid.UUID
	if err := db.Raw(`SELECT policy_id FROM confirmation_policy_heads WHERE blockchain_id = ?`,
		fixture.BlockchainID).Row().Scan(&policyID); err != nil {
		t.Fatalf("load the confirmation policy: %v", err)
	}
	blockID, txID, eventID := uuid.New(), uuid.New(), uuid.New()
	// Every hex digit of the ids: two digits each gave 256 hashes, and a test's five seeds collided about once in 40.
	hex := func(id uuid.UUID) string { return "0x" + strings.Repeat(strings.ReplaceAll(id.String(), "-", ""), 2) }
	blockHash, txHash := hex(blockID), hex(txID)
	position := time.Now().UnixNano() % 1_000_000_000
	testutil.MustExec(t, db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status,
			created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, now(), 'canonical', now(), now())`,
		blockID, fixture.BlockchainID, position, blockHash, "0x"+strings.Repeat("cd", 32))
	testutil.MustExec(t, db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state,
			effective_policy_id, effective_policy_version, required_confirmation_count,
			current_confirmation_count, remaining_confirmation_count, progress_percent, confirmed_at,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1, 1, ?::int, 1 - ?::int, 100 * ?::int,
			CASE WHEN ?::int = 1 THEN now() END, now(), false, now(), now())`,
		txID, fixture.BlockchainID, txHash, blockID, position, blockHash, state, policyID,
		confirmations, confirmations, confirmations, confirmations)
	testutil.MustExec(t, db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, event_key, tx_id, event_kind, source, status,
			finality, allowlist_revision, event_time, created_at, updated_at, chain_transaction_id
		) VALUES (?, ?, ?, ?, ?, ?, ?, 'transfer', 'node', 'canonical', ?, 1, now(), now(), now(), ?)`,
		eventID, fixture.BlockchainID, blockID, position, blockHash, "xrpl:"+txHash+":0", txHash, finality, txID)
	testutil.MustExec(t, db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, wallet_id, address, amount,
			raw_amount, kind, created_at
		) VALUES (?, ?, ?, ?, 0, ?, ?, ?, ?::numeric / 1000000, ?, 'balance_delta', now())`,
		uuid.New(), fixture.BlockchainID, eventID, "receiver:"+address, fixture.NativeAssetID, walletID, address,
		drops, drops)
}

// Every sweep leaves its deposit account's base reserve, so a payout of what counted it would wait for good.
func TestAvailableXRPLeavesOutEachCreditedDepositAccountsReserve(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := seedXRPLFloorNetwork(t, db)
	fixture.credit(t, db, fixture.NativeAssetID, "100")
	observeTreasuryReserve(t, db, fixture.BlockchainID, 1)
	requireBalance(t, runtimeBalances(t, db, fixture.BlockchainID)[fixture.NativeAssetID], "100", "88", true)

	seedXRPLDepositAccount(t, db, fixture, "rPT1Sjq2YGrBMTttX4GZHjKu9dyfzbpAYe", "confirmed")
	seedXRPLDepositAccount(t, db, fixture, "rf1BiGeXwwQoi8Z2ueFYTEXSwuJYfV2Jpn", "confirmed")
	// Allocated and never paid: no account on the ledger, so no reserve.
	seedXRPLDepositAccount(t, db, fixture, "r9cZA1mLK5R5Am25ArfXFmqgNwjZgnfk59", "")
	// Paid but not yet confirmed: confirmed does not count its 100 XRP, so available keeps out none of it.
	seedXRPLDepositAccount(t, db, fixture, "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh", "detected")
	// Funded before the history the node serves, as on testnet, then paid out: none of its reserve is in confirmed.
	seedXRPLDepositAccount(t, db, fixture, "rLNaPoKeeBjZe2qs6x52yVPZpZ8td4dc6w", "debited")
	requireBalance(t, runtimeBalances(t, db, fixture.BlockchainID)[fixture.NativeAssetID], "100", "68", true)
}

// The treasury's account reserve is XRP no payout can ever take; unobserved, it could be all of it.
func TestAvailableXRPLeavesOutTheTreasurysAccountReserve(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := seedXRPLFloorNetwork(t, db)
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
	t.Parallel()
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
		State:              models.ChainAssetStateActive, VerifiedPosition: new(int64), Verification: datatypes.JSON("{}"),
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
	t.Parallel()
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
