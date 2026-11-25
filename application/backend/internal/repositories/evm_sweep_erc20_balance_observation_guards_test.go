package repositories_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const erc20ObservationContract = "0x1111111111111111111111111111111111111111"

type erc20ObservationRowFixture struct {
	db          *gorm.DB
	asset       outboundAssetFixture
	observation models.EVMSweepERC20BalanceObservation
}

func TestEVMSweepERC20BalanceObservationRejectsInvalidAtomicValues(t *testing.T) {
	t.Parallel()
	fixture := newERC20ObservationRowFixture(t)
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

func TestEVMSweepERC20BalanceObservationRejectsAddressAndAssetShape(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		constraint string
		mutate     func(*models.EVMSweepERC20BalanceObservation)
	}{
		{
			name: "zero source", constraint: "ck_evm_sweep_erc20_balance_observations_source_address_shape",
			mutate: func(candidate *models.EVMSweepERC20BalanceObservation) {
				candidate.SourceAddress = "0x0000000000000000000000000000000000000000"
			},
		},
		{
			name: "uppercase source", constraint: "ck_evm_sweep_erc20_balance_observations_source_address_shape",
			mutate: func(candidate *models.EVMSweepERC20BalanceObservation) {
				candidate.SourceAddress = strings.ToUpper(candidate.SourceAddress)
			},
		},
		{
			name:       "zero contract",
			constraint: "ck_evm_sweep_erc20_balance_observations_token_contract_address_",
			mutate: func(candidate *models.EVMSweepERC20BalanceObservation) {
				candidate.TokenContractAddress = "0x0000000000000000000000000000000000000000"
			},
		},
		{
			name:       "uppercase contract",
			constraint: "ck_evm_sweep_erc20_balance_observations_token_contract_address_",
			mutate: func(candidate *models.EVMSweepERC20BalanceObservation) {
				candidate.TokenContractAddress = strings.ToUpper(candidate.TokenContractAddress)
			},
		},
		{
			name: "zero block hash", constraint: "evm_sweep_erc20_balance_observations_block_hash_check",
			mutate: func(candidate *models.EVMSweepERC20BalanceObservation) {
				candidate.BlockHash = "0x" + strings.Repeat("0", 64)
			},
		},
		{
			name: "invalid provider", constraint: "evm_sweep_erc20_balance_observations_provider_check",
			mutate: func(candidate *models.EVMSweepERC20BalanceObservation) {
				candidate.Provider = "Primary RPC"
			},
		},
		{
			name: "zero eip155 fence", constraint: "evm_sweep_erc20_balance_observations_eip155_chain_id_check",
			mutate: func(candidate *models.EVMSweepERC20BalanceObservation) {
				candidate.EIP155ChainID = eip155Fence(0)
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
			fixture := newERC20ObservationRowFixture(t)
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

func TestEVMSweepERC20BalanceObservationIsAppendOnly(t *testing.T) {
	t.Parallel()
	fixture := newERC20ObservationRowFixture(t)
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

func newERC20ObservationRowFixture(t *testing.T) erc20ObservationRowFixture {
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
	return erc20ObservationRowFixture{
		db:    db,
		asset: asset,
		observation: models.EVMSweepERC20BalanceObservation{
			ID: uuid.New(), EVMSweepItemID: item.ID, BlockchainID: asset.BlockchainID,
			TokenChainAssetID: asset.TokenAssetID, NativeChainAssetID: asset.NativeAssetID,
			CheckpointID: checkpoint.ID, CheckpointVersion: checkpoint.Version,
			ConfirmationPolicyID: policyID, ConfirmationPolicyVersion: 1,
			BlockID: block.ID, BlockPosition: block.Position,
			BlockHash: strings.ToLower(*block.BlockHash), SourceAddress: strings.ToLower(item.SourceAddress),
			TokenContractAddress: erc20ObservationContract, EIP155ChainID: eip155Fence(8453),
			Provider: "primary-rpc", ConfirmedEffectsTokenBalanceAtomic: testutil.MustParseExactAmount("1"),
			NodeTokenBalanceAtomic:              testutil.MustParseExactAmount("2"),
			ConfirmedEffectsNativeBalanceAtomic: testutil.MustParseExactAmount("3"),
			NodeNativeBalanceAtomic:             testutil.MustParseExactAmount("4"),
			ObservedAt:                          time.Now().UTC().Truncate(time.Microsecond),
		},
	}
}

func insertERC20Observation(t *testing.T, fixture erc20ObservationRowFixture) {
	t.Helper()
	if err := fixture.db.Omit(clause.Associations).Create(&fixture.observation).Error; err != nil {
		t.Fatalf("create valid ERC-20 balance observation: %v", err)
	}
}

func cloneERC20ObservationWithAtomic(
	t *testing.T,
	fixture erc20ObservationRowFixture,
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
