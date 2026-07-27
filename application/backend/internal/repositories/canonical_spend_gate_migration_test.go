package repositories_test

import (
	"strings"
	"testing"
	"time"

	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// The outbound fixture already provisions one healthy canonical checkpoint on
// the EVM stream, which is what makes it a working money path. These tests
// mutate that checkpoint rather than adding another, so each one isolates a
// single property of the gate.
const spendGateCheckpointError = "canonical checkpoint is unavailable"

type spendGateFixture struct {
	db           *gorm.DB
	blockchainID uuid.UUID
	assetID      uuid.UUID
	withdrawalID uuid.UUID
	accountID    uuid.UUID
}

func seedSpendGateFixture(t *testing.T) spendGateFixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	account := createOutboundAccount(t, db, fixture, fixture.NativeAssetID)

	withdrawalID := uuid.New()
	if err := db.Exec(`
		INSERT INTO withdrawals (
			id, project_id, blockchain_id, chain_asset_id, allowlist_revision,
			source, amount, raw_amount, destination_type, destination_address,
			fee_policy, status, requested_by, created_at, updated_at
		) VALUES (
			?, ?, ?, ?, 1, 'treasury', 1, '1', 'address', 'destination-address',
			'normal', 'queued', 'spend-gate-test', now(), now()
		)
	`, withdrawalID, outboundDefaultProjectID, fixture.BlockchainID,
		fixture.NativeAssetID).Error; err != nil {
		t.Fatalf("seed withdrawal: %v", err)
	}
	return spendGateFixture{
		db: db, blockchainID: fixture.BlockchainID, assetID: fixture.NativeAssetID,
		withdrawalID: withdrawalID, accountID: account.ID,
	}
}

// reserve attempts the insert the gate guards. A reservation must also satisfy
// the signing-lease guard from migration 8, which this fixture deliberately
// does not satisfy — so a gate that admits still yields that later, unrelated
// refusal. Every assertion below is therefore about which refusal occurs.
func (f spendGateFixture) reserve() error {
	return f.db.Exec(`
		INSERT INTO withdrawal_reservations (
			id, withdrawal_id, project_id, blockchain_id, chain_asset_id,
			project_asset_account_id, purpose, amount, raw_amount, status,
			reservation_token, withdrawal_fencing_token, reserved_by,
			created_at, updated_at
		) VALUES (
			?, ?, ?, ?, ?, ?, 'principal', 1, '1', 'active',
			gen_random_uuid(), 1, 'spend-gate-test', now(), now()
		)
	`, uuid.New(), f.withdrawalID, outboundDefaultProjectID, f.blockchainID,
		f.assetID, f.accountID).Error
}

func (f spendGateFixture) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if err := f.db.Exec(query, args...).Error; err != nil {
		t.Fatalf("mutate spend gate fixture: %v", err)
	}
}

// TestSpendGateAdmitsAHealthyNonEVMCheckpoint proves the gate recognises a
// canonical lane that is not EVM's. Before this migration the same checkpoint
// was invisible to it.
func TestSpendGateAdmitsAHealthyNonEVMCheckpoint(t *testing.T) {
	fixture := seedSpendGateFixture(t)
	fixture.exec(t, `
		UPDATE chain_sync_checkpoints SET stream = 'live:tron:canonical:v1'
		 WHERE blockchain_id = ? AND stream = 'live:evm:canonical:v1'
	`, fixture.blockchainID)

	err := fixture.reserve()
	if err != nil && strings.Contains(err.Error(), spendGateCheckpointError) {
		t.Fatalf("gate refused a healthy Tron checkpoint: %v", err)
	}
}

// TestSpendGateRefusesAStaleNonEVMCheckpoint proves the health conditions apply
// to every chain, not only to EVM. A stale scanner means the ledger may not yet
// know about a reorg, so no new money may be committed against it.
func TestSpendGateRefusesAStaleNonEVMCheckpoint(t *testing.T) {
	fixture := seedSpendGateFixture(t)
	fixture.exec(t, `
		UPDATE chain_sync_checkpoints
		   SET stream = 'live:tron:canonical:v1', scanner_stale = true, scanner_lag = 7
		 WHERE blockchain_id = ? AND stream = 'live:evm:canonical:v1'
	`, fixture.blockchainID)

	err := fixture.reserve()
	if err == nil || !strings.Contains(err.Error(), spendGateCheckpointError) {
		t.Fatalf("reservation on a stale Tron checkpoint = %v", err)
	}
}

// TestSpendGateRefusesAHaltedNonEVMCheckpoint proves a halted scanner closes
// spending on its chain too.
func TestSpendGateRefusesAHaltedNonEVMCheckpoint(t *testing.T) {
	fixture := seedSpendGateFixture(t)
	fixture.exec(t, `
		UPDATE chain_sync_checkpoints
		   SET stream = 'live:tron:canonical:v1',
		       halted_at = now(), halt_reason = 'test halt'
		 WHERE blockchain_id = ? AND stream = 'live:evm:canonical:v1'
	`, fixture.blockchainID)

	err := fixture.reserve()
	if err == nil || !strings.Contains(err.Error(), spendGateCheckpointError) {
		t.Fatalf("reservation on a halted Tron checkpoint = %v", err)
	}
}

// TestSpendGateRefusesACanonicalNetworkWithNoCheckpoint is the hole this
// migration closes: a provisioned canonical network whose lane has not
// established a cursor must not admit money.
func TestSpendGateRefusesACanonicalNetworkWithNoCheckpoint(t *testing.T) {
	fixture := seedSpendGateFixture(t)
	// The network stays canonical through its immutable runtime identity even
	// with no cursor, which is precisely the state that must refuse.
	fixture.exec(t, `
		INSERT INTO chain_runtime_identities (
			blockchain_id, namespace, reference, activated_at,
			created_by, change_reason, created_at
		) VALUES (?, 'tron', '0xcd8690dc', now(), 'spend-gate-test', 'test', now())
		ON CONFLICT (blockchain_id) DO NOTHING
	`, fixture.blockchainID)
	fixture.exec(t, `DELETE FROM chain_sync_checkpoints WHERE blockchain_id = ?`,
		fixture.blockchainID)

	err := fixture.reserve()
	if err == nil || !strings.Contains(err.Error(), spendGateCheckpointError) {
		t.Fatalf("reservation on a canonical network with no cursor = %v", err)
	}
}

// TestSpendGateRefusesAmbiguousCanonicalLanes proves two lanes on one network
// cannot admit a spend: they disagree about the same chain, so neither is
// authoritative.
func TestSpendGateRefusesAmbiguousCanonicalLanes(t *testing.T) {
	fixture := seedSpendGateFixture(t)
	fixture.exec(t, `
		INSERT INTO chain_sync_checkpoints (
			id, blockchain_id, stream, next_position, last_block_id,
			last_block_hash, allowlist_revision, version,
			observed_position, observed_hash, node_heads_observed_at,
			last_successful_scan_at, scanner_stale, scanner_lag,
			created_at, updated_at
		)
		SELECT gen_random_uuid(), blockchain_id, 'live:tron:canonical:v1',
		       next_position, last_block_id, last_block_hash, allowlist_revision,
		       version, observed_position, observed_hash, node_heads_observed_at,
		       last_successful_scan_at, scanner_stale, scanner_lag, now(), now()
		  FROM chain_sync_checkpoints
		 WHERE blockchain_id = ? AND stream = 'live:evm:canonical:v1'
	`, fixture.blockchainID)

	err := fixture.reserve()
	if err == nil || !strings.Contains(err.Error(), spendGateCheckpointError) {
		t.Fatalf("reservation with two canonical lanes = %v", err)
	}
}

// TestSpendGateLeavesNonCanonicalChainsAlone proves the migration does not take
// working money paths offline. Bitcoin, Solana and XRPL have no canonical
// runtime yet; refusing their withdrawals would guard a risk they do not carry.
func TestSpendGateLeavesNonCanonicalChainsAlone(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	// A chain code is immutable, so this network is built non-canonical from
	// the start: no EVM-shaped code, no runtime identity, no checkpoint.
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	assetID, accountID, withdrawalID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	decimals := 8
	verifiedPosition := int64(0)

	rows := []any{
		&models.Coin{
			ID: coinID, Code: "btc-" + suffix, Name: "Bitcoin",
			Symbol: "BTC", IsActive: true,
		},
		&models.Chain{
			ID: chainID, Code: "bitcoin-" + suffix, Name: "Bitcoin",
			Symbol: "BTC", NativeCoinID: &coinID, IsActive: true,
		},
		&models.Blockchain{
			ID: blockchainID, ChainID: chainID, Name: "Bitcoin spend gate test",
			Symbol: "BTC", Network: models.BlockchainNetwork(models.BitcoinMainnet),
		},
		&models.AssetAllowlistRevision{
			BlockchainID: blockchainID, Revision: 1, AssetCount: 1,
			Manifest: datatypes.JSON([]byte(
				`[{"asset_id":"` + assetID.String() + `","asset_key":"native","standard":"native",` +
					`"amount_model":"atomic_integer","decimals":8,"identity":{"kind":"native"}}]`)),
			ContentHash: "sha256:" + assetID.String(), CreatedBy: "spend-gate-test",
			ActivatedAt: time.Now().UTC(), CreatedAt: time.Now().UTC().Add(-time.Second),
		},
		&models.CanonicalAsset{
			ID: assetID, CoinID: coinID, BlockchainID: blockchainID, AssetKey: "native",
			Standard: models.AssetStandardNative, AmountModel: ledger.AmountModelAtomicInteger,
			Decimals: &decimals, Identity: datatypes.JSON([]byte(`{"kind":"native"}`)),
			RegisteredRevision: 1,
		},
		&models.ChainAssetState{
			ChainAssetID: assetID, BlockchainID: blockchainID,
			State: models.ChainAssetStateActive, DepositEnabled: true,
			WithdrawEnabled: true, SweepEnabled: false, AllowlistRevision: 1,
			VerifiedPosition: &verifiedPosition,
			Verification:     datatypes.JSON([]byte(`{"source":"spend-gate-test"}`)),
		},
		&models.ProjectAssetAccount{
			ID: accountID, ProjectID: outboundDefaultProjectID, BlockchainID: blockchainID,
			ChainAssetID: assetID, Status: models.ProjectAssetAccountStatusActive,
			Metadata: datatypes.JSON([]byte(`{"spend_gate_test":true}`)),
		},
	}
	for _, row := range rows {
		if err := db.Omit(clause.Associations).Create(row).Error; err != nil {
			t.Fatalf("seed non-canonical network %T: %v", row, err)
		}
	}
	if err := db.Exec(`
		INSERT INTO withdrawals (
			id, project_id, blockchain_id, chain_asset_id, allowlist_revision,
			source, amount, raw_amount, destination_type, destination_address,
			fee_policy, status, requested_by, created_at, updated_at
		) VALUES (
			?, ?, ?, ?, 1, 'treasury', 1, '1', 'address', 'destination-address',
			'normal', 'queued', 'spend-gate-test', now(), now()
		)
	`, withdrawalID, outboundDefaultProjectID, blockchainID, assetID).Error; err != nil {
		t.Fatalf("seed withdrawal: %v", err)
	}

	fixture := spendGateFixture{
		db: db, blockchainID: blockchainID, assetID: assetID,
		withdrawalID: withdrawalID, accountID: accountID,
	}
	err := fixture.reserve()
	if err != nil && strings.Contains(err.Error(), spendGateCheckpointError) {
		t.Fatalf("gate refused a chain that has no canonical runtime: %v", err)
	}
}

// TestSpendGateMigration31RoundTrips proves the change applies and reverts
// cleanly, and that the downgrade refuses once a non-EVM canonical network
// exists — narrowing the gate back would silently stop checking it.
func TestSpendGateMigration31RoundTrips(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	testutil.ApplyDownMigrationsFrom(t, db, 31)
	if functionExists(t, db, "enforce_healthy_canonical_checkpoint_for_reservation") {
		t.Fatal("the chain-neutral gate survived migration 31 down")
	}
	if !functionExists(t, db, "enforce_healthy_evm_checkpoint_for_reservation") {
		t.Fatal("migration 31 down did not restore migration 15's gate")
	}

	testutil.ApplyUpMigrationsFrom(t, db, 31)
	if !functionExists(t, db, "enforce_healthy_canonical_checkpoint_for_reservation") {
		t.Fatal("the chain-neutral gate is missing after migration 31 reapply")
	}
	if functionExists(t, db, "enforce_healthy_evm_checkpoint_for_reservation") {
		t.Fatal("migration 31 left the EVM-only gate behind")
	}

	// A live non-EVM lane is what the downgrade must refuse: its withdrawals are
	// being gated right now, and narrowing the gate would silently unguard them.
	fixture := seedOutboundAssetFixture(t, db)
	if err := db.Exec(`
		UPDATE chain_sync_checkpoints SET stream = 'live:tron:canonical:v1'
		 WHERE blockchain_id = ? AND stream = 'live:evm:canonical:v1'
	`, fixture.BlockchainID).Error; err != nil {
		t.Fatalf("seed non-EVM canonical checkpoint: %v", err)
	}
	teardown := testutil.ConcatenatedDownMigrationsFrom(t, 31)
	if err := db.Exec(teardown).Error; err == nil {
		t.Fatal("migration 31 downgrade succeeded with a live non-EVM canonical lane")
	}
}

func functionExists(t *testing.T, db *gorm.DB, name string) bool {
	t.Helper()
	var exists bool
	if err := db.Raw(`
		SELECT EXISTS (
			SELECT 1 FROM pg_proc AS routine
			  JOIN pg_namespace AS schema ON schema.oid = routine.pronamespace
			 WHERE schema.nspname = 'public' AND routine.proname = ?
		)
	`, name).Scan(&exists).Error; err != nil {
		t.Fatalf("inspect function %s: %v", name, err)
	}
	return exists
}
