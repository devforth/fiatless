package repositories_test

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const erc20ObservationContract = "0x1111111111111111111111111111111111111111"

type erc20ObservationMigrationFixture struct {
	db          *gorm.DB
	asset       outboundAssetFixture
	observation models.EVMSweepERC20BalanceObservation
}

func TestEVMSweepERC20BalanceObservationMigrationRoundTrip(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	testutil.ApplyDownMigrationsFrom(t, db, 21)
	if evmSweepRelationExists(t, db, "evm_sweep_erc20_balance_observations") {
		t.Fatal("ERC-20 balance observation relation survived migration 21 down")
	}

	testutil.ApplyUpMigrationsFrom(t, db, 21)
	if !evmSweepRelationExists(t, db, "evm_sweep_erc20_balance_observations") {
		t.Fatal("ERC-20 balance observation relation missing after migration 21 reapply")
	}
	wantColumns := []string{
		"id", "evm_sweep_item_id", "blockchain_id", "token_chain_asset_id",
		"native_chain_asset_id", "checkpoint_id", "checkpoint_version",
		"confirmation_policy_id", "confirmation_policy_version", "block_id",
		"block_position", "block_hash", "source_address", "token_contract_address",
		"eip155_chain_id", "provider", "confirmed_effects_token_balance_atomic",
		"node_token_balance_atomic", "confirmed_effects_native_balance_atomic",
		"node_native_balance_atomic", "observed_at",
	}
	var gotColumns []string
	if err := db.Raw(`
		SELECT column_name
		  FROM information_schema.columns
		 WHERE table_schema = 'public'
		   AND table_name = 'evm_sweep_erc20_balance_observations'
		 ORDER BY ordinal_position
	`).Scan(&gotColumns).Error; err != nil {
		t.Fatal(err)
	}
	if strings.Join(gotColumns, ",") != strings.Join(wantColumns, ",") {
		t.Fatalf("ERC-20 observation columns = %v, want %v", gotColumns, wantColumns)
	}
	for _, name := range []string{
		"fk_evm_sweep_erc20_observations_item",
		"fk_evm_sweep_erc20_observations_token_asset",
		"fk_evm_sweep_erc20_observations_native_asset",
		"fk_evm_sweep_erc20_observations_checkpoint",
		"fk_evm_sweep_erc20_observations_policy",
		"fk_evm_sweep_erc20_observations_block",
		"uq_evm_sweep_erc20_observations_identity",
		"uq_evm_sweep_erc20_observations_evidence",
		"ck_evm_sweep_erc20_observations_assets",
		"ck_evm_sweep_erc20_observations_confirmed_token",
		"ck_evm_sweep_erc20_observations_node_token",
		"ck_evm_sweep_erc20_observations_confirmed_native",
		"ck_evm_sweep_erc20_observations_node_native",
	} {
		if !evmSweepConstraintExists(t, db, name) {
			t.Fatalf("ERC-20 observation constraint %s is missing", name)
		}
	}
}

func TestEVMSweepERC20BalanceObservationMigrationRejectsInvalidAtomicValues(t *testing.T) {
	fixture := newERC20ObservationMigrationFixture(t)
	insertERC20Observation(t, fixture)
	for _, column := range []string{
		"confirmed_token", "node_token", "confirmed_native", "node_native",
	} {
		for _, invalid := range []string{
			"-1", "0.1",
			"115792089237316195423570985008687907853269984665640564039457584007913129639936",
			"NaN", "Infinity", "-Infinity",
		} {
			err := cloneERC20ObservationWithAtomic(t, fixture, column, invalid)
			var postgresError *pgconn.PgError
			if !errors.As(err, &postgresError) || postgresError.Code != "23514" {
				t.Fatalf("invalid %s atomic balance %q error = %T %v", column, invalid, err, err)
			}
		}
	}
}

func TestEVMSweepERC20BalanceObservationMigrationRejectsAddressAndAssetShape(t *testing.T) {
	tests := []struct {
		name       string
		constraint string
		mutate     func(*models.EVMSweepERC20BalanceObservation)
	}{
		{
			name: "zero source",
			mutate: func(candidate *models.EVMSweepERC20BalanceObservation) {
				candidate.SourceAddress = "0x0000000000000000000000000000000000000000"
			},
		},
		{
			name: "uppercase source",
			mutate: func(candidate *models.EVMSweepERC20BalanceObservation) {
				candidate.SourceAddress = strings.ToUpper(candidate.SourceAddress)
			},
		},
		{
			name: "zero contract",
			mutate: func(candidate *models.EVMSweepERC20BalanceObservation) {
				candidate.TokenContractAddress = "0x0000000000000000000000000000000000000000"
			},
		},
		{
			name: "uppercase contract",
			mutate: func(candidate *models.EVMSweepERC20BalanceObservation) {
				candidate.TokenContractAddress = strings.ToUpper(candidate.TokenContractAddress)
			},
		},
		{
			name: "zero block hash",
			mutate: func(candidate *models.EVMSweepERC20BalanceObservation) {
				candidate.BlockHash = "0x" + strings.Repeat("0", 64)
			},
		},
		{
			name: "invalid provider",
			mutate: func(candidate *models.EVMSweepERC20BalanceObservation) {
				candidate.Provider = "Primary RPC"
			},
		},
		{
			name: "same token and native asset", constraint: "ck_evm_sweep_erc20_observations_assets",
			mutate: func(candidate *models.EVMSweepERC20BalanceObservation) {
				candidate.NativeChainAssetID = candidate.TokenChainAssetID
			},
		},
		{
			name: "item token mismatch", constraint: "fk_evm_sweep_erc20_observations_item",
			mutate: func(candidate *models.EVMSweepERC20BalanceObservation) {
				candidate.TokenChainAssetID, candidate.NativeChainAssetID =
					candidate.NativeChainAssetID, candidate.TokenChainAssetID
			},
		},
		{
			name: "unknown native asset", constraint: "fk_evm_sweep_erc20_observations_native_asset",
			mutate: func(candidate *models.EVMSweepERC20BalanceObservation) {
				candidate.NativeChainAssetID = uuid.New()
			},
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := newERC20ObservationMigrationFixture(t)
			candidate := fixture.observation
			testCase.mutate(&candidate)
			err := fixture.db.Omit(clause.Associations).Create(&candidate).Error
			var postgresError *pgconn.PgError
			if !errors.As(err, &postgresError) || postgresError.Code != "23514" && postgresError.Code != "23503" {
				t.Fatalf("invalid ERC-20 observation error = %T %v", err, err)
			}
			if testCase.constraint != "" && postgresError.ConstraintName != testCase.constraint {
				t.Fatalf("invalid ERC-20 observation constraint = %s, want %s",
					postgresError.ConstraintName, testCase.constraint)
			}
		})
	}
}

func TestEVMSweepERC20BalanceObservationMigrationIsAppendOnly(t *testing.T) {
	fixture := newERC20ObservationMigrationFixture(t)
	insertERC20Observation(t, fixture)
	for operation, err := range map[string]error{
		"update": fixture.db.Model(&models.EVMSweepERC20BalanceObservation{}).
			Where("id = ?", fixture.observation.ID).Update("provider", "other-rpc").Error,
		"delete": fixture.db.Delete(
			&models.EVMSweepERC20BalanceObservation{}, "id = ?", fixture.observation.ID,
		).Error,
	} {
		var postgresError *pgconn.PgError
		if !errors.As(err, &postgresError) || postgresError.Code != "55000" {
			t.Fatalf("ERC-20 observation %s error = %T %v", operation, err, err)
		}
	}
}

func TestEVMSweepERC20BalanceObservationDownRefusesCapabilityAndEvidence(t *testing.T) {
	t.Run("enabled capability", func(t *testing.T) {
		db := testutil.NewPostgresDB(t)
		asset := seedOutboundAssetFixture(t, db)
		ensureSweepFixtureEnabled(t, db, asset)

		err := db.Transaction(func(tx *gorm.DB) error {
			return tx.Exec(evmSweepERC20ObservationDownBody(t)).Error
		})
		if err == nil || !strings.Contains(err.Error(), "EVM sweep capability is enabled") {
			t.Fatalf("down while capability enabled = %v", err)
		}
		if !evmSweepRelationExists(t, db, "evm_sweep_erc20_balance_observations") {
			t.Fatal("refused migration 21 down removed evidence table")
		}
	})

	t.Run("retained evidence", func(t *testing.T) {
		fixture := newERC20ObservationMigrationFixture(t)
		insertERC20Observation(t, fixture)
		disableSweepFixture(t, fixture.db, fixture.asset)

		err := fixture.db.Transaction(func(tx *gorm.DB) error {
			return tx.Exec(evmSweepERC20ObservationDownBody(t)).Error
		})
		if err == nil || !strings.Contains(err.Error(), "ERC-20 sweep balance evidence exists") {
			t.Fatalf("down with retained evidence = %v", err)
		}
		if !evmSweepRelationExists(t, fixture.db, "evm_sweep_erc20_balance_observations") {
			t.Fatal("refused migration 21 down removed evidence table")
		}
	})
}

func newERC20ObservationMigrationFixture(t *testing.T) erc20ObservationMigrationFixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	asset := seedOutboundAssetFixture(t, db)
	wallet := newSweepDepositWallet(t, db, asset)
	session := newQueuedSweepSessionForAsset(t, db, asset, asset.TokenAssetID)
	item := newSweepItem(session, wallet)
	if err := db.Omit(clause.Associations).Create(&item).Error; err != nil {
		t.Fatalf("create ERC-20 observation item: %v", err)
	}

	var checkpoint models.ChainSyncCheckpoint
	if err := db.Where("blockchain_id = ? AND stream = ?", asset.BlockchainID,
		"live:evm:canonical:v1").Take(&checkpoint).Error; err != nil {
		t.Fatalf("load ERC-20 observation checkpoint: %v", err)
	}
	var block models.ChainBlock
	if checkpoint.LastBlockID == nil ||
		db.Where("id = ?", checkpoint.LastBlockID).Take(&block).Error != nil {
		t.Fatal("load ERC-20 observation block")
	}
	policyID := seedNativeObservationPolicy(t, db, asset.BlockchainID)
	return erc20ObservationMigrationFixture{
		db:    db,
		asset: asset,
		observation: models.EVMSweepERC20BalanceObservation{
			ID: uuid.New(), EVMSweepItemID: item.ID, BlockchainID: asset.BlockchainID,
			TokenChainAssetID: asset.TokenAssetID, NativeChainAssetID: asset.NativeAssetID,
			CheckpointID: checkpoint.ID, CheckpointVersion: checkpoint.Version,
			ConfirmationPolicyID: policyID, ConfirmationPolicyVersion: 1,
			BlockID: block.ID, BlockPosition: block.Position,
			BlockHash: strings.ToLower(*block.BlockHash), SourceAddress: strings.ToLower(item.SourceAddress),
			TokenContractAddress: erc20ObservationContract, EIP155ChainID: models.EIP155Fence(8453),
			Provider: "primary-rpc", ConfirmedEffectsTokenBalanceAtomic: ledger.MustParseExactAmount("1"),
			NodeTokenBalanceAtomic:              ledger.MustParseExactAmount("2"),
			ConfirmedEffectsNativeBalanceAtomic: ledger.MustParseExactAmount("3"),
			NodeNativeBalanceAtomic:             ledger.MustParseExactAmount("4"),
			ObservedAt:                          time.Now().UTC().Truncate(time.Microsecond),
		},
	}
}

func insertERC20Observation(t *testing.T, fixture erc20ObservationMigrationFixture) {
	t.Helper()
	if err := fixture.db.Omit(clause.Associations).Create(&fixture.observation).Error; err != nil {
		t.Fatalf("create valid ERC-20 balance observation: %v", err)
	}
}

func cloneERC20ObservationWithAtomic(
	t *testing.T,
	fixture erc20ObservationMigrationFixture,
	column string,
	value string,
) error {
	t.Helper()
	policyID := seedObservationConstraintPolicy(t, fixture.db, fixture.asset.BlockchainID)
	return fixture.db.Exec(`
		INSERT INTO evm_sweep_erc20_balance_observations (
			id, evm_sweep_item_id, blockchain_id, token_chain_asset_id,
			native_chain_asset_id, checkpoint_id, checkpoint_version,
			confirmation_policy_id, confirmation_policy_version, block_id,
			block_position, block_hash, source_address, token_contract_address,
			eip155_chain_id, provider, confirmed_effects_token_balance_atomic,
			node_token_balance_atomic, confirmed_effects_native_balance_atomic,
			node_native_balance_atomic, observed_at
		)
		SELECT ?, evm_sweep_item_id, blockchain_id, token_chain_asset_id,
		       native_chain_asset_id, checkpoint_id, checkpoint_version,
		       ?, 1, block_id, block_position, block_hash, source_address,
		       token_contract_address, eip155_chain_id, provider,
		       CASE WHEN ? = 'confirmed_token' THEN ?::numeric
		            ELSE confirmed_effects_token_balance_atomic END,
		       CASE WHEN ? = 'node_token' THEN ?::numeric
		            ELSE node_token_balance_atomic END,
		       CASE WHEN ? = 'confirmed_native' THEN ?::numeric
		            ELSE confirmed_effects_native_balance_atomic END,
		       CASE WHEN ? = 'node_native' THEN ?::numeric
		            ELSE node_native_balance_atomic END,
		       clock_timestamp()
		  FROM evm_sweep_erc20_balance_observations
		 WHERE id = ?
	`, uuid.New(), policyID,
		column, value, column, value, column, value, column, value,
		fixture.observation.ID).Error
}

func evmSweepERC20ObservationDownBody(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve migration 21 test path")
	}
	raw, err := os.ReadFile(filepath.Join(
		filepath.Dir(file), "..", "..", "migrations",
		"21_evm_sweep_erc20_balance_observations.down.sql",
	))
	if err != nil {
		t.Fatal(err)
	}
	body := strings.TrimSpace(string(raw))
	body = strings.TrimSpace(strings.TrimPrefix(body, "BEGIN;"))
	return strings.TrimSpace(strings.TrimSuffix(body, "COMMIT;"))
}
