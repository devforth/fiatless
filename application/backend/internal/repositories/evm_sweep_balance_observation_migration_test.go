package repositories_test

import (
	"context"
	"errors"
	"math/big"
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

func TestEVMSweepBalanceObservationMigrationRoundTrip(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	testutil.ApplyDownMigrationsFrom(t, db, 19)
	if evmSweepRelationExists(t, db, "evm_sweep_balance_observations") {
		t.Fatal("balance observation relation survived migration 19 down")
	}
	if evmSweepConstraintExists(t, db, "uq_evm_sweep_items_id_blockchain") {
		t.Fatal("balance observation item candidate key survived migration 19 down")
	}

	testutil.ApplyUpMigrationsFrom(t, db, 19)
	if !evmSweepRelationExists(t, db, "evm_sweep_balance_observations") {
		t.Fatal("balance observation relation missing after migration 19 reapply")
	}
	if !evmSweepConstraintExists(t, db, "uq_evm_sweep_items_id_blockchain") {
		t.Fatal("balance observation item candidate key missing after migration 19 reapply")
	}
	wantColumns := []string{
		"id", "evm_sweep_item_id", "blockchain_id", "checkpoint_id", "checkpoint_version",
		"confirmation_policy_id", "confirmation_policy_version", "block_id", "block_position",
		"block_hash", "source_address", "eip155_chain_id",
		"provider", "confirmed_effects_balance_atomic", "node_balance_atomic", "observed_at",
	}
	var gotColumns []string
	if err := db.Raw(`
		SELECT column_name
		  FROM information_schema.columns
		 WHERE table_schema = 'public' AND table_name = 'evm_sweep_balance_observations'
		 ORDER BY ordinal_position
	`).Scan(&gotColumns).Error; err != nil {
		t.Fatal(err)
	}
	if strings.Join(gotColumns, ",") != strings.Join(wantColumns, ",") {
		t.Fatalf("balance observation columns = %v, want %v", gotColumns, wantColumns)
	}
}

func TestEVMSweepBalanceObservationMigrationRejectsInvalidAtomicValues(t *testing.T) {
	fixture := newNativeObservationFixture(t, "1")
	node := &fakeNativeBalanceNode{
		chainID: bigIntForMigrationTest("8453"), balance: bigIntForMigrationTest("1"),
	}
	observed, _, err := fixture.store.ObserveNativeBalance(
		context.Background(), fixture.item.ID,
		nativeObservationNetwork(t, fixture, "primary-rpc", node),
	)
	if err != nil {
		t.Fatalf("create valid balance evidence: %v", err)
	}
	maximum := "115792089237316195423570985008687907853269984665640564039457584007913129639935"
	maximumPolicyID := seedObservationConstraintPolicy(t, fixture.db, fixture.asset.BlockchainID)
	maximumObservation := observed
	maximumObservation.ID = uuid.New()
	maximumObservation.ConfirmationPolicyID = maximumPolicyID
	maximumObservation.NodeBalanceAtomic = ledger.MustParseExactAmount(maximum)
	if err := fixture.db.Omit(clause.Associations).Create(&maximumObservation).Error; err != nil {
		t.Fatalf("store uint256 maximum: %v", err)
	}
	for _, column := range []string{"confirmed", "node"} {
		for _, invalid := range []string{
			"-1", "0.1",
			"115792089237316195423570985008687907853269984665640564039457584007913129639936",
			"NaN", "Infinity", "-Infinity",
		} {
			policyID := seedObservationConstraintPolicy(t, fixture.db, fixture.asset.BlockchainID)
			err := fixture.db.Exec(`
			INSERT INTO evm_sweep_balance_observations (
				id, evm_sweep_item_id, blockchain_id, checkpoint_id, checkpoint_version,
				confirmation_policy_id, confirmation_policy_version, block_id,
				block_position, block_hash, source_address, eip155_chain_id, provider,
				confirmed_effects_balance_atomic,
				node_balance_atomic, observed_at
			)
			SELECT ?, evm_sweep_item_id, blockchain_id, checkpoint_id, checkpoint_version,
			       ?, 1, block_id, block_position, block_hash, source_address,
			       eip155_chain_id, provider,
			       CASE WHEN ? THEN ?::numeric ELSE confirmed_effects_balance_atomic END,
			       CASE WHEN ? THEN ?::numeric ELSE node_balance_atomic END,
			       clock_timestamp()
			  FROM evm_sweep_balance_observations
			 WHERE id = ?
		`, uuid.New(), policyID,
				column == "confirmed", invalid, column == "node", invalid, observed.ID).Error
			var postgresError *pgconn.PgError
			if !errors.As(err, &postgresError) || postgresError.Code != "23514" {
				t.Fatalf("invalid %s atomic balance %q error = %T %v", column, invalid, err, err)
			}
		}
	}
}

func TestEVMSweepBalanceObservationMigrationIsAppendOnly(t *testing.T) {
	fixture := newNativeObservationFixture(t, "1")
	node := &fakeNativeBalanceNode{
		chainID: bigIntForMigrationTest("8453"), balance: bigIntForMigrationTest("1"),
	}
	observed, _, err := fixture.store.ObserveNativeBalance(
		context.Background(), fixture.item.ID,
		nativeObservationNetwork(t, fixture, "primary-rpc", node),
	)
	if err != nil {
		t.Fatalf("create valid balance evidence: %v", err)
	}
	for operation, err := range map[string]error{
		"update": fixture.db.Model(&models.EVMSweepBalanceObservation{}).
			Where("id = ?", observed.ID).Update("provider", "other-rpc").Error,
		"delete": fixture.db.Delete(&models.EVMSweepBalanceObservation{}, "id = ?", observed.ID).Error,
	} {
		var postgresError *pgconn.PgError
		if !errors.As(err, &postgresError) || postgresError.Code != "55000" {
			t.Fatalf("observation %s error = %T %v", operation, err, err)
		}
	}
	var count int64
	if err := fixture.db.Model(&models.EVMSweepBalanceObservation{}).
		Where("id = ?", observed.ID).Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("immutable observation count = %d, %v", count, err)
	}
}

func TestEVMSweepBalanceObservationMigrationRejectsBrokenForeignKeys(t *testing.T) {
	fixture := newNativeObservationFixture(t, "1")
	node := &fakeNativeBalanceNode{
		chainID: bigIntForMigrationTest("8453"), balance: bigIntForMigrationTest("1"),
	}
	observed, _, err := fixture.store.ObserveNativeBalance(
		context.Background(), fixture.item.ID,
		nativeObservationNetwork(t, fixture, "primary-rpc", node),
	)
	if err != nil {
		t.Fatalf("create valid balance evidence: %v", err)
	}
	tests := []struct {
		name       string
		constraint string
		mutate     func(*models.EVMSweepBalanceObservation)
	}{
		{
			name: "item", constraint: "fk_evm_sweep_balance_observations_item",
			mutate: func(candidate *models.EVMSweepBalanceObservation) {
				candidate.EVMSweepItemID = uuid.New()
			},
		},
		{
			name: "checkpoint", constraint: "fk_evm_sweep_balance_observations_checkpoint",
			mutate: func(candidate *models.EVMSweepBalanceObservation) {
				candidate.CheckpointID = uuid.New()
			},
		},
		{
			name: "policy", constraint: "fk_evm_sweep_balance_observations_policy",
			mutate: func(candidate *models.EVMSweepBalanceObservation) {
				candidate.ConfirmationPolicyID = uuid.New()
			},
		},
		{
			name: "block", constraint: "fk_evm_sweep_balance_observations_block",
			mutate: func(candidate *models.EVMSweepBalanceObservation) {
				candidate.BlockID = uuid.New()
			},
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			candidate := observed
			candidate.ID = uuid.New()
			// Keep the evidence uniqueness key distinct unless the policy itself
			// is the foreign key under test.
			if testCase.name != "policy" {
				candidate.ConfirmationPolicyID = seedObservationConstraintPolicy(
					t, fixture.db, fixture.asset.BlockchainID,
				)
			}
			testCase.mutate(&candidate)
			err := fixture.db.Omit(clause.Associations).Create(&candidate).Error
			var postgresError *pgconn.PgError
			if !errors.As(err, &postgresError) || postgresError.ConstraintName != testCase.constraint {
				t.Fatalf("broken %s FK error = %T %v", testCase.name, err, err)
			}
		})
	}
}

func TestEVMSweepBalanceObservationDownRefusesCapabilityAndEvidence(t *testing.T) {
	t.Run("enabled capability", func(t *testing.T) {
		db := testutil.NewPostgresDB(t)
		fixture := seedOutboundAssetFixture(t, db)
		ensureSweepFixtureEnabled(t, db, fixture)

		err := db.Transaction(func(tx *gorm.DB) error { return tx.Exec(evmSweepObservationDownBody(t)).Error })
		if err == nil || !strings.Contains(err.Error(), "EVM sweep capability is enabled") {
			t.Fatalf("down while capability enabled = %v", err)
		}
		if !evmSweepRelationExists(t, db, "evm_sweep_balance_observations") {
			t.Fatal("refused observation down removed evidence table")
		}
	})

	t.Run("retained evidence", func(t *testing.T) {
		fixture := newNativeObservationFixture(t, "1")
		node := &fakeNativeBalanceNode{
			chainID: bigIntForMigrationTest("8453"), balance: bigIntForMigrationTest("1"),
		}
		if _, _, err := fixture.store.ObserveNativeBalance(
			context.Background(), fixture.item.ID,
			nativeObservationNetwork(t, fixture, "primary-rpc", node),
		); err != nil {
			t.Fatalf("create balance evidence: %v", err)
		}
		disableSweepFixture(t, fixture.db, fixture.asset)

		err := fixture.db.Transaction(func(tx *gorm.DB) error {
			return tx.Exec(evmSweepObservationDownBody(t)).Error
		})
		if err == nil || !strings.Contains(err.Error(), "sweep balance evidence exists") {
			t.Fatalf("down with retained evidence = %v", err)
		}
		if !evmSweepRelationExists(t, fixture.db, "evm_sweep_balance_observations") {
			t.Fatal("refused observation down removed evidence table")
		}
	})
}

func evmSweepConstraintExists(t *testing.T, db *gorm.DB, name string) bool {
	t.Helper()
	var exists bool
	if err := db.Raw(`SELECT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = ?)`, name).
		Scan(&exists).Error; err != nil {
		t.Fatalf("inspect constraint %s: %v", name, err)
	}
	return exists
}

func evmSweepObservationDownBody(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve migration test path")
	}
	raw, err := os.ReadFile(filepath.Join(
		filepath.Dir(file), "..", "..", "migrations",
		"19_evm_sweep_native_balance_observations.down.sql",
	))
	if err != nil {
		t.Fatal(err)
	}
	body := strings.TrimSpace(string(raw))
	body = strings.TrimSpace(strings.TrimPrefix(body, "BEGIN;"))
	return strings.TrimSpace(strings.TrimSuffix(body, "COMMIT;"))
}

func bigIntForMigrationTest(raw string) *big.Int {
	value, ok := new(big.Int).SetString(raw, 10)
	if !ok {
		panic("invalid migration test integer")
	}
	return value
}

func seedObservationConstraintPolicy(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) uuid.UUID {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Microsecond)
	required := int64(1)
	policy := models.ConfirmationPolicy{
		ID: uuid.New(), BlockchainID: blockchainID, Version: 1,
		Mode: models.ConfirmationPolicyModeCount, RequiredConfirmationCount: &required,
		CreatedBy: "observation-constraint-test", ChangeReason: "constraint fixture",
		ActivatedAt: now, CreatedAt: now,
	}
	if err := db.Omit(clause.Associations).Create(&policy).Error; err != nil {
		t.Fatalf("create observation constraint policy: %v", err)
	}
	return policy.ID
}
