package repositories_test

import (
	"errors"
	"testing"
	"time"

	"fiatless/internal/ledger"
	"fiatless/internal/models"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm/clause"
)

// The migration-23 backfill test stood here. It built a plan row in the pre-freshness
// shape, upgraded, and checked plan_generation and fee_quote_started_at were filled
// in. That repair is unreachable by construction now: the baseline creates both plan
// tables complete with both columns, so no pre-freshness row can ever exist.

func TestEVMSweepNativePlanFreshnessConstraintsAndGenerations(t *testing.T) {
	fixture := newNativePlanFixture(t)
	valid := newValidNativePlan(fixture)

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
	fixture := newERC20PlanFixture(t)
	valid := newValidERC20Plan(fixture)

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
	fixture nativePlanFixture,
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
	fixture erc20PlanFixture,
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
