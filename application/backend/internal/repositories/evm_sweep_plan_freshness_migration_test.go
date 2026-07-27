package repositories_test

import (
	"errors"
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

func TestEVMSweepPlanFreshnessMigrationBackfillsRetainedEvidence(t *testing.T) {
	t.Run("native", func(t *testing.T) {
		fixture := newNativePlanMigrationFixture(t)
		disableSweepFixture(t, fixture.db, fixture.asset)
		testutil.ApplyDownMigrationsFrom(t, fixture.db, 23)

		plan := newValidNativePlanForMigrationTest(fixture)
		if err := fixture.db.Omit(
			clause.Associations, "PlanGeneration", "FeeQuoteStartedAt",
		).Create(&plan).Error; err != nil {
			t.Fatalf("create migration-20 native plan: %v", err)
		}
		drainSweepSessionForRoleCutover(t, fixture.db, fixture.session.ID)
		testutil.ApplyUpMigrationsFrom(t, fixture.db, 23)

		var persisted models.EVMSweepNativePlan
		if err := fixture.db.First(&persisted, "id = ?", plan.ID).Error; err != nil {
			t.Fatal(err)
		}
		if persisted.PlanGeneration != 1 || persisted.FeeQuoteStartedAt == nil ||
			!persisted.FeeQuoteStartedAt.Equal(persisted.PlannedAt) {
			t.Fatalf("backfilled native plan = generation:%d quote:%v planned:%s",
				persisted.PlanGeneration, persisted.FeeQuoteStartedAt, persisted.PlannedAt)
		}
		assertPlanFreshnessTriggerStillImmutable(
			t, fixture.db, "evm_sweep_native_plans", plan.ID,
		)
	})

	t.Run("ERC-20", func(t *testing.T) {
		fixture := newERC20PlanMigrationFixture(t)
		disableSweepFixture(t, fixture.db, fixture.asset)
		testutil.ApplyDownMigrationsFrom(t, fixture.db, 23)

		plan := newValidERC20PlanForMigrationTest(fixture)
		if err := fixture.db.Omit(
			clause.Associations, "PlanGeneration", "FeeQuoteStartedAt",
		).Create(&plan).Error; err != nil {
			t.Fatalf("create migration-22 ERC-20 plan: %v", err)
		}
		drainSweepSessionForRoleCutover(t, fixture.db, fixture.session.ID)
		testutil.ApplyUpMigrationsFrom(t, fixture.db, 23)

		var persisted models.EVMSweepERC20Plan
		if err := fixture.db.First(&persisted, "id = ?", plan.ID).Error; err != nil {
			t.Fatal(err)
		}
		if persisted.PlanGeneration != 1 || persisted.FeeQuoteStartedAt == nil ||
			!persisted.FeeQuoteStartedAt.Equal(persisted.PlannedAt) {
			t.Fatalf("backfilled ERC-20 plan = generation:%d quote:%v planned:%s",
				persisted.PlanGeneration, persisted.FeeQuoteStartedAt, persisted.PlannedAt)
		}
		assertPlanFreshnessTriggerStillImmutable(
			t, fixture.db, "evm_sweep_erc20_plans", plan.ID,
		)
	})
}

func drainSweepSessionForRoleCutover(t *testing.T, db *gorm.DB, sessionID uuid.UUID) {
	t.Helper()
	result := db.Model(&models.EVMSweepSession{}).Where("id = ?", sessionID).Updates(map[string]any{
		"status":       models.EVMSweepSessionStatusFailed,
		"failure_code": "migration_role_cutover_test",
	})
	if result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("drain sweep session for role cutover: rows=%d err=%v", result.RowsAffected, result.Error)
	}
}

func TestEVMSweepNativePlanFreshnessConstraintsAndGenerations(t *testing.T) {
	fixture := newNativePlanMigrationFixture(t)
	valid := newValidNativePlanForMigrationTest(fixture)

	for _, testCase := range []struct {
		name       string
		constraint string
		mutate     func(*models.EVMSweepNativePlan)
	}{
		{name: "zero generation", constraint: "ck_evm_sweep_native_plans_generation", mutate: func(plan *models.EVMSweepNativePlan) {
			plan.PlanGeneration = 0
		}},
		{name: "fee quote missing", constraint: "ck_evm_sweep_native_plans_fee_quote_started_at", mutate: func(plan *models.EVMSweepNativePlan) {
			plan.FeeQuoteStartedAt = nil
		}},
		{name: "fee quote after plan", constraint: "ck_evm_sweep_native_plans_fee_quote_started_at", mutate: func(plan *models.EVMSweepNativePlan) {
			value := plan.PlannedAt.Add(time.Microsecond)
			plan.FeeQuoteStartedAt = &value
		}},
		{name: "no-fee plan carries quote time", constraint: "ck_evm_sweep_native_plans_fee_quote_started_at", mutate: func(plan *models.EVMSweepNativePlan) {
			makeNativePlanNoFee(plan)
		}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			candidate := valid
			candidate.ID = uuid.New()
			testCase.mutate(&candidate)
			assertPlanFreshnessConstraint(t,
				fixture.db.Omit(clause.Associations).Create(&candidate).Error,
				"23514", testCase.constraint,
			)
		})
	}

	if err := fixture.db.Omit(clause.Associations).Create(&valid).Error; err != nil {
		t.Fatalf("create generation-one native plan: %v", err)
	}
	secondObservation := cloneNativePlanObservation(t, fixture)
	second := valid
	second.ID = uuid.New()
	second.BalanceObservationID = secondObservation.ID
	second.PlanGeneration = 2
	if err := fixture.db.Omit(clause.Associations).Create(&second).Error; err != nil {
		t.Fatalf("create generation-two native plan: %v", err)
	}

	duplicateObservation := second
	duplicateObservation.ID = uuid.New()
	duplicateObservation.PlanGeneration = 3
	assertPlanFreshnessConstraint(t,
		fixture.db.Omit(clause.Associations).Create(&duplicateObservation).Error,
		"23505", "uq_evm_sweep_native_plans_observation",
	)

	thirdObservation := cloneNativePlanObservation(t, fixture)
	duplicateGeneration := second
	duplicateGeneration.ID = uuid.New()
	duplicateGeneration.BalanceObservationID = thirdObservation.ID
	assertPlanFreshnessConstraint(t,
		fixture.db.Omit(clause.Associations).Create(&duplicateGeneration).Error,
		"23505", "uq_evm_sweep_native_plans_generation",
	)
}

func TestEVMSweepERC20PlanFreshnessConstraintsAndGenerations(t *testing.T) {
	fixture := newERC20PlanMigrationFixture(t)
	valid := newValidERC20PlanForMigrationTest(fixture)

	for _, testCase := range []struct {
		name       string
		constraint string
		mutate     func(*models.EVMSweepERC20Plan)
	}{
		{name: "negative generation", constraint: "ck_evm_sweep_erc20_plans_generation", mutate: func(plan *models.EVMSweepERC20Plan) {
			plan.PlanGeneration = -1
		}},
		{name: "fee quote missing", constraint: "ck_evm_sweep_erc20_plans_fee_quote_started_at", mutate: func(plan *models.EVMSweepERC20Plan) {
			plan.FeeQuoteStartedAt = nil
		}},
		{name: "fee quote after plan", constraint: "ck_evm_sweep_erc20_plans_fee_quote_started_at", mutate: func(plan *models.EVMSweepERC20Plan) {
			value := plan.PlannedAt.Add(time.Microsecond)
			plan.FeeQuoteStartedAt = &value
		}},
		{name: "skip plan carries quote time", constraint: "ck_evm_sweep_erc20_plans_fee_quote_started_at", mutate: func(plan *models.EVMSweepERC20Plan) {
			makeERC20PlanNoFee(plan)
		}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			candidate := valid
			candidate.ID = uuid.New()
			testCase.mutate(&candidate)
			assertPlanFreshnessConstraint(t,
				fixture.db.Omit(clause.Associations).Create(&candidate).Error,
				"23514", testCase.constraint,
			)
		})
	}

	if err := fixture.db.Omit(clause.Associations).Create(&valid).Error; err != nil {
		t.Fatalf("create generation-one ERC-20 plan: %v", err)
	}
	secondObservation := cloneERC20PlanObservation(t, fixture)
	second := valid
	second.ID = uuid.New()
	second.ERC20BalanceObservationID = secondObservation.ID
	second.PlanGeneration = 2
	if err := fixture.db.Omit(clause.Associations).Create(&second).Error; err != nil {
		t.Fatalf("create generation-two ERC-20 plan: %v", err)
	}

	duplicateObservation := second
	duplicateObservation.ID = uuid.New()
	duplicateObservation.PlanGeneration = 3
	assertPlanFreshnessConstraint(t,
		fixture.db.Omit(clause.Associations).Create(&duplicateObservation).Error,
		"23505", "uq_evm_sweep_erc20_plans_observation",
	)

	thirdObservation := cloneERC20PlanObservation(t, fixture)
	duplicateGeneration := second
	duplicateGeneration.ID = uuid.New()
	duplicateGeneration.ERC20BalanceObservationID = thirdObservation.ID
	assertPlanFreshnessConstraint(t,
		fixture.db.Omit(clause.Associations).Create(&duplicateGeneration).Error,
		"23505", "uq_evm_sweep_erc20_plans_generation",
	)
}

func TestEVMSweepPlanFreshnessMigrationDownGuardsAndRoundTrips(t *testing.T) {
	t.Run("enabled capability", func(t *testing.T) {
		db := testutil.NewPostgresDB(t)
		asset := seedOutboundAssetFixture(t, db)
		ensureSweepFixtureEnabled(t, db, asset)

		err := db.Transaction(func(tx *gorm.DB) error {
			return tx.Exec(evmSweepPlanFreshnessDownBody(t)).Error
		})
		if postgresCode(err) != "55000" ||
			!strings.Contains(err.Error(), "EVM sweep capability is enabled") {
			t.Fatalf("migration 23 enabled down = %T %v", err, err)
		}
		if !evmSweepColumnExists(t, db, "evm_sweep_native_plans", "plan_generation") {
			t.Fatal("refused migration 23 down removed freshness columns")
		}
	})

	t.Run("empty disabled", func(t *testing.T) {
		db := testutil.NewPostgresDB(t)
		testutil.ApplyDownMigrationsFrom(t, db, 23)
		for _, table := range []string{"evm_sweep_native_plans", "evm_sweep_erc20_plans"} {
			for _, column := range []string{"plan_generation", "fee_quote_started_at"} {
				if evmSweepColumnExists(t, db, table, column) {
					t.Fatalf("migration 23 down retained %s.%s", table, column)
				}
			}
		}
		for _, constraint := range []string{
			"uq_evm_sweep_native_plans_item", "uq_evm_sweep_erc20_plans_item",
		} {
			if !evmSweepConstraintExists(t, db, constraint) {
				t.Fatalf("migration 23 down did not restore %s", constraint)
			}
		}

		testutil.ApplyUpMigrationsFrom(t, db, 23)
		for _, table := range []string{"evm_sweep_native_plans", "evm_sweep_erc20_plans"} {
			if !evmSweepColumnExists(t, db, table, "plan_generation") ||
				!evmSweepColumnExists(t, db, table, "fee_quote_started_at") {
				t.Fatalf("migration 23 reapply omitted freshness columns from %s", table)
			}
			assertNoPlanGenerationDefault(t, db, table)
		}
	})
}

func makeNativePlanNoFee(plan *models.EVMSweepNativePlan) {
	plan.Outcome = models.EVMSweepNativePlanOutcomeZeroBalance
	plan.BalanceCeilingAtomic = ledger.ExactAmount{}
	plan.FeePolicy = "none"
	plan.FeeMode = models.EVMSweepFeeModeNone
	plan.FeePolicyDigest = ""
	plan.FeeProvider = ""
	plan.FeeObservedBlockPosition = 0
	plan.FeeObservedBlockHash = ""
	plan.FeeObservedBaseFeeAtomic = ledger.ExactAmount{}
	plan.GasLimit = 0
	plan.LegacyGasPriceAtomic = ledger.ExactAmount{}
	plan.MaxPriorityFeeAtomic = ledger.ExactAmount{}
	plan.MaxFeePerGasAtomic = ledger.ExactAmount{}
	plan.MaximumFeeAtomic = ledger.ExactAmount{}
	plan.AmountAtomic = ledger.ExactAmount{}
}

func makeERC20PlanNoFee(plan *models.EVMSweepERC20Plan) {
	plan.Outcome = models.EVMSweepERC20PlanOutcomeZeroBalance
	plan.TokenBalanceCeilingAtomic = ledger.ExactAmount{}
	plan.TokenAmountAtomic = ledger.ExactAmount{}
	plan.FeePolicy = "none"
	plan.FeePolicyDigest = ""
	plan.AggregateMaximumFeeAtomic = ledger.ExactAmount{}
}

func cloneNativePlanObservation(
	t *testing.T,
	fixture nativePlanMigrationFixture,
) models.EVMSweepBalanceObservation {
	t.Helper()
	observation := fixture.observation
	observation.ID = uuid.New()
	observation.ConfirmationPolicyID = seedObservationConstraintPolicy(
		t, fixture.db, fixture.asset.BlockchainID,
	)
	observation.ObservedAt = time.Now().UTC().Truncate(time.Microsecond)
	if err := fixture.db.Omit(clause.Associations).Create(&observation).Error; err != nil {
		t.Fatalf("create next native plan observation: %v", err)
	}
	return observation
}

func cloneERC20PlanObservation(
	t *testing.T,
	fixture erc20PlanMigrationFixture,
) models.EVMSweepERC20BalanceObservation {
	t.Helper()
	observation := fixture.observation
	observation.ID = uuid.New()
	observation.ConfirmationPolicyID = seedObservationConstraintPolicy(
		t, fixture.db, fixture.asset.BlockchainID,
	)
	observation.ObservedAt = time.Now().UTC().Truncate(time.Microsecond)
	if err := fixture.db.Omit(clause.Associations).Create(&observation).Error; err != nil {
		t.Fatalf("create next ERC-20 plan observation: %v", err)
	}
	return observation
}

func assertPlanFreshnessConstraint(
	t *testing.T,
	err error,
	wantCode string,
	wantConstraint string,
) {
	t.Helper()
	var postgresError *pgconn.PgError
	if !errors.As(err, &postgresError) || postgresError.Code != wantCode ||
		postgresError.ConstraintName != wantConstraint {
		t.Fatalf("plan freshness constraint = %T %v, want SQLSTATE %s constraint %s",
			err, err, wantCode, wantConstraint)
	}
}

func assertPlanFreshnessTriggerStillImmutable(
	t *testing.T,
	db *gorm.DB,
	table string,
	planID uuid.UUID,
) {
	t.Helper()
	err := db.Table(table).Where("id = ?", planID).Update("plan_generation", 2).Error
	if postgresCode(err) != "55000" {
		t.Fatalf("%s immutability after backfill = %T %v", table, err, err)
	}
}

func evmSweepColumnExists(t *testing.T, db *gorm.DB, table string, column string) bool {
	t.Helper()
	var exists bool
	if err := db.Raw(`
		SELECT EXISTS (
			SELECT 1
			  FROM information_schema.columns
			 WHERE table_schema = 'public' AND table_name = ? AND column_name = ?
		)
	`, table, column).Scan(&exists).Error; err != nil {
		t.Fatalf("inspect %s.%s: %v", table, column, err)
	}
	return exists
}

func assertNoPlanGenerationDefault(t *testing.T, db *gorm.DB, table string) {
	t.Helper()
	var defaultValue string
	result := db.Raw(`
		SELECT COALESCE(column_default, '')
		  FROM information_schema.columns
		 WHERE table_schema = 'public' AND table_name = ?
		   AND column_name = 'plan_generation'
	`, table).Scan(&defaultValue)
	if result.Error != nil || result.RowsAffected != 1 || defaultValue != "" {
		t.Fatalf("%s plan_generation default = %v (rows=%d err=%v)",
			table, defaultValue, result.RowsAffected, result.Error)
	}
}

func evmSweepPlanFreshnessDownBody(t *testing.T) string {
	t.Helper()
	return testutil.ConcatenatedDownMigrationsFrom(t, 23)
}
