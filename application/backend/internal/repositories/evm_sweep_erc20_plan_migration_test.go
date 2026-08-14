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
	"gorm.io/gorm/clause"
)

type erc20PlanMigrationFixture struct {
	erc20ObservationMigrationFixture
	item    models.EVMSweepItem
	session models.EVMSweepSession
}

func TestTheERC20SweepPlanSchemaIsInstalled(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	for table, want := range map[string][]string{
		"evm_sweep_erc20_plans": {
			"id", "evm_sweep_item_id", "erc20_balance_observation_id", "blockchain_id",
			"token_chain_asset_id", "native_chain_asset_id", "token_contract_address",
			"source_address", "treasury_address", "eip155_chain_id", "sweep_policy_digest",
			"token_balance_ceiling_atomic", "native_balance_ceiling_atomic",
			"minimum_sweep_amount_atomic", "retain_amount_atomic", "token_amount_atomic",
			"fee_policy", "fee_policy_digest", "outcome", "aggregate_maximum_fee_atomic",
			"planned_at", "plan_generation", "fee_quote_started_at",
		},
		"evm_sweep_erc20_plan_legs": {
			"id", "erc20_plan_id", "blockchain_id", "ordinal", "kind",
			"depends_on_leg_id", "from_address", "to_address", "value_atomic", "calldata",
			"calldata_digest", "fee_observed_block_position", "fee_observed_block_hash",
			"fee_observed_base_fee_atomic", "fee_provider", "fee_mode", "gas_limit",
			"legacy_gas_price_atomic", "max_priority_fee_atomic", "max_fee_per_gas_atomic",
			"maximum_fee_atomic",
		},
	} {
		if !evmSweepRelationExists(t, db, table) {
			t.Fatalf("ERC-20 plan relation %s missing after migration 22 reapply", table)
		}
		var got []string
		if err := db.Raw(`
			SELECT column_name
			  FROM information_schema.columns
			 WHERE table_schema = 'public' AND table_name = ?
			 ORDER BY ordinal_position
		`, table).Scan(&got).Error; err != nil {
			t.Fatal(err)
		}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("%s columns = %v, want %v", table, got, want)
		}
	}

	for constraint, want := range map[string]string{
		"fk_evm_sweep_erc20_plans_item":           "evm_sweep_item_id,blockchain_id,token_chain_asset_id",
		"fk_evm_sweep_erc20_plans_observation":    "erc20_balance_observation_id,evm_sweep_item_id,blockchain_id",
		"uq_evm_sweep_erc20_plans_observation":    "erc20_balance_observation_id",
		"uq_evm_sweep_erc20_plans_generation":     "evm_sweep_item_id,plan_generation",
		"fk_evm_sweep_erc20_plan_legs_plan":       "erc20_plan_id,blockchain_id",
		"fk_evm_sweep_erc20_plan_legs_dependency": "depends_on_leg_id,erc20_plan_id",
		"uq_evm_sweep_erc20_plan_legs_ordinal":    "erc20_plan_id,ordinal",
		"uq_evm_sweep_erc20_plan_legs_kind":       "erc20_plan_id,kind",
	} {
		assertNativePlanConstraintColumns(t, db, constraint, want)
	}
}

func TestEVMSweepERC20PlanMigrationRejectsInvalidPlanValues(t *testing.T) {
	fixture := newERC20PlanMigrationFixture(t)
	valid := newValidERC20PlanForMigrationTest(fixture)
	overflow := ledger.MustParseExactAmount(
		"115792089237316195423570985008687907853269984665640564039457584007913129639936",
	)

	tests := []struct {
		name   string
		mutate func(*models.EVMSweepERC20Plan)
	}{
		{name: "negative token ceiling", mutate: func(plan *models.EVMSweepERC20Plan) {
			plan.TokenBalanceCeilingAtomic = ledger.MustParseExactAmount("-1")
		}},
		{name: "fractional native ceiling", mutate: func(plan *models.EVMSweepERC20Plan) {
			plan.NativeBalanceCeilingAtomic = ledger.MustParseExactAmount("0.1")
		}},
		{name: "zero minimum", mutate: func(plan *models.EVMSweepERC20Plan) {
			plan.MinimumSweepAmountAtomic = ledger.ExactAmount{}
		}},
		{name: "overflow retain", mutate: func(plan *models.EVMSweepERC20Plan) {
			plan.RetainAmountAtomic = overflow
		}},
		{name: "fractional token amount", mutate: func(plan *models.EVMSweepERC20Plan) {
			plan.TokenAmountAtomic = ledger.MustParseExactAmount("0.5")
		}},
		{name: "overflow aggregate fee", mutate: func(plan *models.EVMSweepERC20Plan) {
			plan.AggregateMaximumFeeAtomic = overflow
		}},
		{name: "invalid fee digest", mutate: func(plan *models.EVMSweepERC20Plan) {
			plan.FeePolicyDigest = "sha256:ABC"
		}},
		{name: "broken token equation", mutate: func(plan *models.EVMSweepERC20Plan) {
			plan.TokenAmountAtomic = ledger.MustParseExactAmount("1")
		}},
		{name: "uppercase contract", mutate: func(plan *models.EVMSweepERC20Plan) {
			plan.TokenContractAddress = strings.ToUpper(plan.TokenContractAddress)
		}},
		{name: "same endpoints", mutate: func(plan *models.EVMSweepERC20Plan) {
			plan.TreasuryAddress = plan.SourceAddress
		}},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			candidate := valid
			candidate.ID = uuid.New()
			testCase.mutate(&candidate)
			err := fixture.db.Omit(clause.Associations).Create(&candidate).Error
			if code := postgresCode(err); code != "23514" {
				t.Fatalf("invalid ERC-20 plan error = %T %v (SQLSTATE %q)", err, err, code)
			}
		})
	}

	unknownObservation := valid
	unknownObservation.ID = uuid.New()
	unknownObservation.ERC20BalanceObservationID = uuid.New()
	err := fixture.db.Omit(clause.Associations).Create(&unknownObservation).Error
	if got := postgresConstraint(err); got != "fk_evm_sweep_erc20_plans_observation" {
		t.Fatalf("unknown observation error = %T %v (constraint %q), want fk_evm_sweep_erc20_plans_observation",
			err, err, got)
	}
	if err := fixture.db.Omit(clause.Associations).Create(&valid).Error; err != nil {
		t.Fatalf("create valid ERC-20 plan: %v", err)
	}
}

func TestEVMSweepERC20PlanMigrationEnforcesLegShapeOrderAndImmutability(t *testing.T) {
	fixture := newERC20PlanMigrationFixture(t)
	plan := newValidERC20PlanForMigrationTest(fixture)
	if err := fixture.db.Omit(clause.Associations).Create(&plan).Error; err != nil {
		t.Fatalf("create ERC-20 plan: %v", err)
	}
	topUp, transfer := newValidERC20LegsForMigrationTest(fixture, plan)
	overflow := ledger.MustParseExactAmount(
		"115792089237316195423570985008687907853269984665640564039457584007913129639936",
	)

	tests := []struct {
		name      string
		candidate models.EVMSweepERC20PlanLeg
		mutate    func(*models.EVMSweepERC20PlanLeg)
	}{
		{name: "fractional top-up value", candidate: topUp, mutate: func(leg *models.EVMSweepERC20PlanLeg) {
			leg.ValueAtomic = ledger.MustParseExactAmount("0.5")
		}},
		{name: "top-up calldata", candidate: topUp, mutate: func(leg *models.EVMSweepERC20PlanLeg) {
			leg.Calldata = []byte{1}
		}},
		{name: "top-up at ordinal one", candidate: topUp, mutate: func(leg *models.EVMSweepERC20PlanLeg) {
			leg.Ordinal = 1
		}},
		{name: "short transfer calldata", candidate: transfer, mutate: func(leg *models.EVMSweepERC20PlanLeg) {
			leg.Calldata = make([]byte, 67)
		}},
		{name: "transfer carries native value", candidate: transfer, mutate: func(leg *models.EVMSweepERC20PlanLeg) {
			leg.ValueAtomic = ledger.MustParseExactAmount("1")
		}},
		{name: "dependent transfer missing dependency", candidate: transfer, mutate: func(leg *models.EVMSweepERC20PlanLeg) {
			leg.DependsOnLegID = nil
		}},
		{name: "self dependency", candidate: transfer, mutate: func(leg *models.EVMSweepERC20PlanLeg) {
			leg.DependsOnLegID = &leg.ID
		}},
		{name: "invalid calldata digest", candidate: transfer, mutate: func(leg *models.EVMSweepERC20PlanLeg) {
			leg.CalldataDigest = "sha256:ABC"
		}},
		{name: "invalid provider", candidate: transfer, mutate: func(leg *models.EVMSweepERC20PlanLeg) {
			leg.FeeProvider = "Primary RPC"
		}},
		{name: "overflow maximum fee", candidate: transfer, mutate: func(leg *models.EVMSweepERC20PlanLeg) {
			leg.MaximumFeeAtomic = overflow
		}},
		{name: "legacy base fee", candidate: transfer, mutate: func(leg *models.EVMSweepERC20PlanLeg) {
			leg.FeeObservedBaseFeeAtomic = ledger.MustParseExactAmount("1")
		}},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			candidate := testCase.candidate
			candidate.ID = uuid.New()
			testCase.mutate(&candidate)
			err := fixture.db.Omit(clause.Associations).Create(&candidate).Error
			if code := postgresCode(err); code != "23514" {
				t.Fatalf("invalid ERC-20 leg error = %T %v (SQLSTATE %q)", err, err, code)
			}
		})
	}

	missingDependency := transfer
	missingDependency.ID = uuid.New()
	missingDependency.DependsOnLegID = uuidPointer(uuid.New())
	err := fixture.db.Omit(clause.Associations).Create(&missingDependency).Error
	if got := postgresConstraint(err); got != "fk_evm_sweep_erc20_plan_legs_dependency" {
		t.Fatalf("unknown leg dependency error = %T %v (constraint %q), want fk_evm_sweep_erc20_plan_legs_dependency",
			err, err, got)
	}

	if err := fixture.db.Omit(clause.Associations).Create(&topUp).Error; err != nil {
		t.Fatalf("create gas top-up leg: %v", err)
	}
	if err := fixture.db.Omit(clause.Associations).Create(&transfer).Error; err != nil {
		t.Fatalf("create dependent token-transfer leg: %v", err)
	}

	duplicatePlan := plan
	duplicatePlan.ID = uuid.New()
	err = fixture.db.Omit(clause.Associations).Create(&duplicatePlan).Error
	// This duplicate shares its item AND its observation, so it violates BOTH fences
	// — uq_evm_sweep_erc20_plans_observation and uq_evm_sweep_erc20_plans_generation.
	// Which one PostgreSQL reports follows the order the constraints were declared,
	// and the baseline emits them alphabetically rather than in the order the pre-v1
	// migrations happened to add them. Pinning one name here was therefore asserting
	// declaration order, not a money property.
	//
	// The property that matters is that a second plan for the same item cannot exist.
	// Each fence is pinned INDIVIDUALLY, by a duplicate that violates only it, in
	// TestEVMSweepERC20PlanFreshnessConstraintsAndGenerations — so nothing is lost by
	// accepting either one here.
	var postgresError *pgconn.PgError
	if !errors.As(err, &postgresError) || postgresError.Code != "23505" ||
		(postgresError.ConstraintName != "uq_evm_sweep_erc20_plans_observation" &&
			postgresError.ConstraintName != "uq_evm_sweep_erc20_plans_generation") {
		t.Fatalf("duplicate item plan error = %T %v (constraint %q), want one of the "+
			"two plan identity fences", err, err, postgresConstraint(err))
	}

	// Legs and plans are separate tables with separate immutability triggers and
	// separate messages, so the expectation is keyed the same way the operations
	// are: getting this wrong (e.g. a leg update actually going through, or
	// landing on the plan's trigger instead of its own) would still leave every
	// map entry with SOME non-nil, SQLSTATE-55000 error and a class-only
	// assertion would never notice.
	for operation, want := range map[string]struct {
		err  error
		want string
	}{
		"update leg": {fixture.db.Model(&models.EVMSweepERC20PlanLeg{}).
			Where("id = ?", transfer.ID).Update("fee_provider", "other-rpc").Error,
			"EVM sweep ERC-20 plan legs are immutable"},
		"delete leg": {fixture.db.Delete(&models.EVMSweepERC20PlanLeg{}, "id = ?", transfer.ID).Error,
			"EVM sweep ERC-20 plan legs are immutable"},
		"update plan": {fixture.db.Model(&models.EVMSweepERC20Plan{}).
			Where("id = ?", plan.ID).Update("fee_policy", "fast").Error,
			"EVM sweep ERC-20 plans are immutable"},
		"delete plan": {fixture.db.Delete(&models.EVMSweepERC20Plan{}, "id = ?", plan.ID).Error,
			"EVM sweep ERC-20 plans are immutable"},
	} {
		if want.err == nil || !strings.Contains(want.err.Error(), want.want) {
			t.Fatalf("ERC-20 plan %s error = %T %v, want %q", operation, want.err, want.err, want.want)
		}
	}
}

func TestEVMSweepERC20PlanMigrationAcceptsSkipWithoutLegs(t *testing.T) {
	for _, outcome := range []models.EVMSweepERC20PlanOutcome{
		models.EVMSweepERC20PlanOutcomeZeroBalance,
		models.EVMSweepERC20PlanOutcomeBelowThreshold,
	} {
		t.Run(string(outcome), func(t *testing.T) {
			fixture := newERC20PlanMigrationFixture(t)
			plan := newValidERC20PlanForMigrationTest(fixture)
			plan.Outcome = outcome
			plan.FeePolicy = "none"
			plan.FeePolicyDigest = ""
			plan.FeeQuoteStartedAt = nil
			plan.TokenAmountAtomic = ledger.ExactAmount{}
			plan.AggregateMaximumFeeAtomic = ledger.ExactAmount{}
			if outcome == models.EVMSweepERC20PlanOutcomeZeroBalance {
				plan.TokenBalanceCeilingAtomic = ledger.ExactAmount{}
			}
			if err := fixture.db.Omit(clause.Associations).Create(&plan).Error; err != nil {
				t.Fatalf("create %s plan: %v", outcome, err)
			}
			var count int64
			if err := fixture.db.Model(&models.EVMSweepERC20PlanLeg{}).
				Where("erc20_plan_id = ?", plan.ID).Count(&count).Error; err != nil || count != 0 {
				t.Fatalf("%s leg count = %d, %v", outcome, count, err)
			}
		})
	}
}

func TestEVMSweepERC20PlanMigrationAcceptsSingleEIP1559TokenLeg(t *testing.T) {
	fixture := newERC20PlanMigrationFixture(t)
	plan := newValidERC20PlanForMigrationTest(fixture)
	plan.NativeBalanceCeilingAtomic = ledger.MustParseExactAmount("780000")
	plan.AggregateMaximumFeeAtomic = ledger.MustParseExactAmount("780000")
	if err := fixture.db.Omit(clause.Associations).Create(&plan).Error; err != nil {
		t.Fatalf("create single-leg ERC-20 plan: %v", err)
	}
	_, transfer := newValidERC20LegsForMigrationTest(fixture, plan)
	transfer.Ordinal = 0
	transfer.DependsOnLegID = nil
	transfer.FeeMode = models.EVMSweepFeeModeEIP1559
	transfer.FeeObservedBaseFeeAtomic = ledger.MustParseExactAmount("10")
	transfer.LegacyGasPriceAtomic = ledger.ExactAmount{}
	transfer.MaxPriorityFeeAtomic = ledger.MustParseExactAmount("2")
	transfer.MaxFeePerGasAtomic = ledger.MustParseExactAmount("12")
	transfer.MaximumFeeAtomic = ledger.MustParseExactAmount("780000")
	if err := fixture.db.Omit(clause.Associations).Create(&transfer).Error; err != nil {
		t.Fatalf("create single EIP-1559 token leg: %v", err)
	}
}

func newERC20PlanMigrationFixture(t *testing.T) erc20PlanMigrationFixture {
	t.Helper()
	observationFixture := newERC20ObservationMigrationFixture(t)
	insertERC20Observation(t, observationFixture)
	var item models.EVMSweepItem
	if err := observationFixture.db.Where("id = ?", observationFixture.observation.EVMSweepItemID).
		Take(&item).Error; err != nil {
		t.Fatalf("load ERC-20 plan item: %v", err)
	}
	var session models.EVMSweepSession
	if err := observationFixture.db.Where("id = ?", item.SessionID).Take(&session).Error; err != nil {
		t.Fatalf("load ERC-20 plan session: %v", err)
	}
	return erc20PlanMigrationFixture{
		erc20ObservationMigrationFixture: observationFixture,
		item:                             item, session: session,
	}
}

func newValidERC20PlanForMigrationTest(fixture erc20PlanMigrationFixture) models.EVMSweepERC20Plan {
	plannedAt := time.Now().UTC().Truncate(time.Microsecond)
	quoteStartedAt := plannedAt.Add(-time.Second)
	return models.EVMSweepERC20Plan{
		ID: uuid.New(), EVMSweepItemID: fixture.item.ID,
		ERC20BalanceObservationID:  fixture.observation.ID,
		BlockchainID:               fixture.asset.BlockchainID,
		TokenChainAssetID:          fixture.asset.TokenAssetID,
		NativeChainAssetID:         fixture.asset.NativeAssetID,
		TokenContractAddress:       fixture.observation.TokenContractAddress,
		SourceAddress:              fixture.observation.SourceAddress,
		TreasuryAddress:            strings.ToLower(fixture.session.TreasuryAddress),
		EIP155ChainID:              fixture.observation.EIP155ChainID,
		SweepPolicyDigest:          fixture.session.SweepPolicyDigest,
		TokenBalanceCeilingAtomic:  ledger.MustParseExactAmount("1000"),
		NativeBalanceCeilingAtomic: ledger.MustParseExactAmount("10000"),
		MinimumSweepAmountAtomic:   ledger.MustParseExactAmount("100"),
		RetainAmountAtomic:         ledger.MustParseExactAmount("100"),
		TokenAmountAtomic:          ledger.MustParseExactAmount("900"),
		FeePolicy:                  "normal", FeePolicyDigest: "sha256:" + strings.Repeat("a", 64),
		Outcome:                   models.EVMSweepERC20PlanOutcomeTransfer,
		AggregateMaximumFeeAtomic: ledger.MustParseExactAmount("107000"),
		PlanGeneration:            1,
		FeeQuoteStartedAt:         &quoteStartedAt,
		PlannedAt:                 plannedAt,
	}
}

func newValidERC20LegsForMigrationTest(
	fixture erc20PlanMigrationFixture,
	plan models.EVMSweepERC20Plan,
) (models.EVMSweepERC20PlanLeg, models.EVMSweepERC20PlanLeg) {
	topUpID := uuid.New()
	base := models.EVMSweepERC20PlanLeg{
		ERC20PlanID: plan.ID, BlockchainID: plan.BlockchainID,
		FeeObservedBlockPosition: fixture.observation.BlockPosition,
		FeeObservedBlockHash:     fixture.observation.BlockHash,
		FeeObservedBaseFeeAtomic: ledger.ExactAmount{}, FeeProvider: "primary-rpc",
		FeeMode:              models.EVMSweepFeeModeLegacy,
		MaxPriorityFeeAtomic: ledger.ExactAmount{}, MaxFeePerGasAtomic: ledger.ExactAmount{},
	}
	topUp := base
	topUp.ID = topUpID
	topUp.Kind = models.EVMSweepERC20PlanLegKindGasTopUp
	topUp.FromAddress = plan.TreasuryAddress
	topUp.ToAddress = plan.SourceAddress
	topUp.ValueAtomic = ledger.MustParseExactAmount("55000")
	topUp.Calldata = []byte{}
	topUp.CalldataDigest = "sha256:" + strings.Repeat("b", 64)
	topUp.GasLimit = 21000
	topUp.LegacyGasPriceAtomic = ledger.MustParseExactAmount("2")
	topUp.MaximumFeeAtomic = ledger.MustParseExactAmount("42000")

	transfer := base
	transfer.ID = uuid.New()
	transfer.Ordinal = 1
	transfer.Kind = models.EVMSweepERC20PlanLegKindTokenTransfer
	transfer.DependsOnLegID = &topUpID
	transfer.FromAddress = plan.SourceAddress
	transfer.ToAddress = plan.TokenContractAddress
	transfer.ValueAtomic = ledger.ExactAmount{}
	transfer.Calldata = make([]byte, 68)
	transfer.CalldataDigest = "sha256:" + strings.Repeat("c", 64)
	transfer.GasLimit = 65000
	transfer.LegacyGasPriceAtomic = ledger.MustParseExactAmount("1")
	transfer.MaximumFeeAtomic = ledger.MustParseExactAmount("65000")
	return topUp, transfer
}

func uuidPointer(value uuid.UUID) *uuid.UUID { return &value }
