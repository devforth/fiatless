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

type erc20PlanMigrationFixture struct {
	erc20ObservationMigrationFixture
	item    models.EVMSweepItem
	session models.EVMSweepSession
}

func TestEVMSweepERC20PlanMigrationRoundTrip(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	testutil.ApplyDownMigrationsFrom(t, db, 22)
	for _, relation := range []string{"evm_sweep_erc20_plans", "evm_sweep_erc20_plan_legs"} {
		if evmSweepRelationExists(t, db, relation) {
			t.Fatalf("ERC-20 plan relation %s survived migration 22 down", relation)
		}
	}

	testutil.ApplyUpMigrationsFrom(t, db, 22)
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
	if code := postgresCode(err); code != "23503" {
		t.Fatalf("unknown observation error = %T %v (SQLSTATE %q)", err, err, code)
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
	if code := postgresCode(err); code != "23503" {
		t.Fatalf("unknown leg dependency error = %T %v (SQLSTATE %q)", err, err, code)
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
	var postgresError *pgconn.PgError
	if !errors.As(err, &postgresError) || postgresError.Code != "23505" ||
		postgresError.ConstraintName != "uq_evm_sweep_erc20_plans_observation" {
		t.Fatalf("duplicate item plan error = %T %v", err, err)
	}

	for operation, err := range map[string]error{
		"update leg": fixture.db.Model(&models.EVMSweepERC20PlanLeg{}).
			Where("id = ?", transfer.ID).Update("fee_provider", "other-rpc").Error,
		"delete leg": fixture.db.Delete(&models.EVMSweepERC20PlanLeg{}, "id = ?", transfer.ID).Error,
		"update plan": fixture.db.Model(&models.EVMSweepERC20Plan{}).
			Where("id = ?", plan.ID).Update("fee_policy", "fast").Error,
		"delete plan": fixture.db.Delete(&models.EVMSweepERC20Plan{}, "id = ?", plan.ID).Error,
	} {
		if code := postgresCode(err); code != "55000" {
			t.Fatalf("ERC-20 plan %s error = %T %v (SQLSTATE %q)", operation, err, err, code)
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

func TestEVMSweepERC20PlanDownGuard(t *testing.T) {
	t.Run("enabled capability", func(t *testing.T) {
		db := testutil.NewPostgresDB(t)
		asset := seedOutboundAssetFixture(t, db)
		ensureSweepFixtureEnabled(t, db, asset)

		err := db.Transaction(func(tx *gorm.DB) error {
			return tx.Exec(evmSweepERC20PlanDownBody(t)).Error
		})
		if code := postgresCode(err); code != "55000" ||
			!strings.Contains(err.Error(), "EVM sweep capability is enabled") {
			t.Fatalf("down with enabled capability = %T %v (SQLSTATE %q)", err, err, code)
		}
		if !evmSweepRelationExists(t, db, "evm_sweep_erc20_plans") {
			t.Fatal("refused migration 22 down removed plan evidence table")
		}
	})

	t.Run("retained evidence", func(t *testing.T) {
		fixture := newERC20PlanMigrationFixture(t)
		plan := newValidERC20PlanForMigrationTest(fixture)
		if err := fixture.db.Omit(clause.Associations).Create(&plan).Error; err != nil {
			t.Fatalf("create retained ERC-20 plan: %v", err)
		}
		disableSweepFixture(t, fixture.db, fixture.asset)

		err := fixture.db.Transaction(func(tx *gorm.DB) error {
			return tx.Exec(evmSweepERC20PlanDownBody(t)).Error
		})
		if code := postgresCode(err); code != "55000" ||
			!strings.Contains(err.Error(), "ERC-20 sweep plan evidence exists") {
			t.Fatalf("down with retained evidence = %T %v (SQLSTATE %q)", err, err, code)
		}
		if !evmSweepRelationExists(t, fixture.db, "evm_sweep_erc20_plans") {
			t.Fatal("refused migration 22 down removed retained plan")
		}
	})

	t.Run("empty disabled", func(t *testing.T) {
		db := testutil.NewPostgresDB(t)
		if err := db.Transaction(func(tx *gorm.DB) error {
			return tx.Exec(evmSweepERC20PlanDownBody(t)).Error
		}); err != nil {
			t.Fatalf("down empty migration 22: %v", err)
		}
		for _, relation := range []string{"evm_sweep_erc20_plan_legs", "evm_sweep_erc20_plans"} {
			if evmSweepRelationExists(t, db, relation) {
				t.Fatalf("successful migration 22 down retained %s", relation)
			}
		}
	})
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

func evmSweepERC20PlanDownBody(t *testing.T) string {
	t.Helper()
	return testutil.ConcatenatedDownMigrationsFrom(t, 22)
}
