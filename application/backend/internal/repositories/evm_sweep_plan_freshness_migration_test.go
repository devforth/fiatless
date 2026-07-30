package repositories_test

import (
	"errors"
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

// The migration-23 backfill test stood here. It built a plan row in the pre-freshness
// shape, upgraded, and checked plan_generation and fee_quote_started_at were filled
// in. That repair is unreachable by construction now: the baseline creates both plan
// tables complete with both columns, so no pre-freshness row can ever exist.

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

// TestASweepPlanGenerationMustBeChosenByItsWriter replaces the migration-23
// down-guard/round-trip test.
//
// Two of that test's three halves were mechanics of version 23 — that its down
// refuses while sweep capability is enabled, and that it restores the pre-23
// uq_..._item constraints. The first is now the baseline's single evidence guard
// (proven by scripts/migrations/prove-evidence-guard.sh); the second describes a
// schema state no deployment will occupy again.
//
// The third half is a live property and was asserted nowhere else: plan_generation
// carries NO column default. That matters for money. The writer assigns the
// generation explicitly while holding the item lock; if the column defaulted to 1,
// a re-plan that forgot to set it would be accepted at a generation nobody chose,
// and two plans for the same item would collide or silently overwrite. A missing
// default is what turns that mistake into an error.
func TestASweepPlanGenerationMustBeChosenByItsWriter(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	for _, table := range []string{"evm_sweep_native_plans", "evm_sweep_erc20_plans"} {
		if !evmSweepColumnExists(t, db, table, "plan_generation") ||
			!evmSweepColumnExists(t, db, table, "fee_quote_started_at") {
			t.Fatalf("%s is missing its freshness columns", table)
		}
		assertNoPlanGenerationDefault(t, db, table)
	}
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
