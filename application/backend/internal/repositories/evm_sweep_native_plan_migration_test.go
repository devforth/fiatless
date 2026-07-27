package repositories_test

import (
	"context"
	"errors"
	"math/big"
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

type nativePlanMigrationFixture struct {
	nativeObservationFixture
	observation models.EVMSweepBalanceObservation
	session     models.EVMSweepSession
}

func TestEVMSweepNativePlanMigrationRoundTrip(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	testutil.ApplyDownMigrationsFrom(t, db, 20)
	if evmSweepRelationExists(t, db, "evm_sweep_native_plans") {
		t.Fatal("native plan relation survived migration 20 down")
	}
	for _, constraint := range []string{
		"uq_evm_sweep_items_id_network_asset",
		"uq_evm_sweep_balance_observations_id_item_network",
	} {
		if evmSweepConstraintExists(t, db, constraint) {
			t.Fatalf("native plan candidate key %s survived migration 20 down", constraint)
		}
	}

	testutil.ApplyUpMigrationsFrom(t, db, 20)
	if !evmSweepRelationExists(t, db, "evm_sweep_native_plans") {
		t.Fatal("native plan relation missing after migration 20 reapply")
	}
	wantColumns := []string{
		"id", "evm_sweep_item_id", "balance_observation_id", "blockchain_id",
		"chain_asset_id", "outcome", "source_address", "destination_address",
		"eip155_chain_id", "sweep_policy_digest", "balance_ceiling_atomic",
		"minimum_sweep_amount_atomic", "retain_amount_atomic", "fee_policy",
		"fee_mode", "fee_policy_digest", "fee_provider", "fee_observed_block_position",
		"fee_observed_block_hash", "fee_observed_base_fee_atomic", "gas_limit",
		"legacy_gas_price_atomic", "max_priority_fee_atomic", "max_fee_per_gas_atomic",
		"maximum_fee_atomic", "amount_atomic", "planned_at", "plan_generation",
		"fee_quote_started_at",
	}
	var gotColumns []string
	if err := db.Raw(`
		SELECT column_name
		  FROM information_schema.columns
		 WHERE table_schema = 'public' AND table_name = 'evm_sweep_native_plans'
		 ORDER BY ordinal_position
	`).Scan(&gotColumns).Error; err != nil {
		t.Fatal(err)
	}
	if strings.Join(gotColumns, ",") != strings.Join(wantColumns, ",") {
		t.Fatalf("native plan columns = %v, want %v", gotColumns, wantColumns)
	}

	for constraint, want := range map[string]string{
		"uq_evm_sweep_items_id_network_asset":               "id,blockchain_id,chain_asset_id",
		"uq_evm_sweep_balance_observations_id_item_network": "id,evm_sweep_item_id,blockchain_id",
		"fk_evm_sweep_native_plans_item":                    "evm_sweep_item_id,blockchain_id,chain_asset_id",
		"fk_evm_sweep_native_plans_observation":             "balance_observation_id,evm_sweep_item_id,blockchain_id",
		"uq_evm_sweep_native_plans_observation":             "balance_observation_id",
		"uq_evm_sweep_native_plans_generation":              "evm_sweep_item_id,plan_generation",
	} {
		assertNativePlanConstraintColumns(t, db, constraint, want)
	}
}

func TestEVMSweepNativePlanMigrationRejectsInvalidRows(t *testing.T) {
	fixture := newNativePlanMigrationFixture(t)
	valid := newValidNativePlanForMigrationTest(fixture)
	uint256Overflow := "115792089237316195423570985008687907853269984665640564039457584007913129639936"

	tests := []struct {
		name   string
		mutate func(*models.EVMSweepNativePlan)
	}{
		{name: "fractional balance ceiling", mutate: func(plan *models.EVMSweepNativePlan) {
			plan.BalanceCeilingAtomic = ledger.MustParseExactAmount("0.5")
		}},
		{name: "zero minimum", mutate: func(plan *models.EVMSweepNativePlan) {
			plan.MinimumSweepAmountAtomic = ledger.ExactAmount{}
		}},
		{name: "negative retain", mutate: func(plan *models.EVMSweepNativePlan) {
			plan.RetainAmountAtomic = ledger.MustParseExactAmount("-1")
		}},
		{name: "uint256 fee overflow", mutate: func(plan *models.EVMSweepNativePlan) {
			plan.MaximumFeeAtomic = ledger.MustParseExactAmount(uint256Overflow)
		}},
		{name: "negative gas limit", mutate: func(plan *models.EVMSweepNativePlan) {
			plan.GasLimit = -1
		}},
		{name: "invalid fee mode shape", mutate: func(plan *models.EVMSweepNativePlan) {
			plan.FeeMode = models.EVMSweepFeeModeNone
		}},
		{name: "invalid fee provider", mutate: func(plan *models.EVMSweepNativePlan) {
			plan.FeeProvider = "Upper Case"
		}},
		{name: "invalid fee policy digest", mutate: func(plan *models.EVMSweepNativePlan) {
			plan.FeePolicyDigest = "sha256:ABC"
		}},
		{name: "invalid fee block hash", mutate: func(plan *models.EVMSweepNativePlan) {
			plan.FeeObservedBlockHash = "0xABC"
		}},
		{name: "uppercase fee block hash", mutate: func(plan *models.EVMSweepNativePlan) {
			plan.FeeObservedBlockHash = "0x" + strings.Repeat("A", 64)
		}},
		{name: "zero fee block hash", mutate: func(plan *models.EVMSweepNativePlan) {
			plan.FeeObservedBlockHash = "0x" + strings.Repeat("0", 64)
		}},
		{name: "negative observed base fee", mutate: func(plan *models.EVMSweepNativePlan) {
			plan.FeeObservedBaseFeeAtomic = ledger.MustParseExactAmount("-1")
		}},
		{name: "fractional observed base fee", mutate: func(plan *models.EVMSweepNativePlan) {
			plan.FeeObservedBaseFeeAtomic = ledger.MustParseExactAmount("0.5")
		}},
		{name: "uint256 observed base fee overflow", mutate: func(plan *models.EVMSweepNativePlan) {
			plan.FeeObservedBaseFeeAtomic = ledger.MustParseExactAmount(uint256Overflow)
		}},
		{name: "legacy with observed base fee", mutate: func(plan *models.EVMSweepNativePlan) {
			plan.FeeObservedBaseFeeAtomic = ledger.MustParseExactAmount("1")
		}},
		{name: "invalid eip1559 ordering", mutate: func(plan *models.EVMSweepNativePlan) {
			plan.FeeMode = models.EVMSweepFeeModeEIP1559
			plan.LegacyGasPriceAtomic = ledger.ExactAmount{}
			plan.MaxPriorityFeeAtomic = ledger.MustParseExactAmount("2")
			plan.MaxFeePerGasAtomic = ledger.MustParseExactAmount("1")
			plan.MaximumFeeAtomic = ledger.MustParseExactAmount("21000")
		}},
		{name: "zero outcome with positive balance", mutate: func(plan *models.EVMSweepNativePlan) {
			plan.Outcome = models.EVMSweepNativePlanOutcomeZeroBalance
		}},
		{name: "below threshold with transfer amount", mutate: func(plan *models.EVMSweepNativePlan) {
			plan.Outcome = models.EVMSweepNativePlanOutcomeBelowThreshold
		}},
		{name: "uppercase source", mutate: func(plan *models.EVMSweepNativePlan) {
			plan.SourceAddress = strings.ToUpper(plan.SourceAddress)
		}},
		{name: "zero destination", mutate: func(plan *models.EVMSweepNativePlan) {
			plan.DestinationAddress = "0x0000000000000000000000000000000000000000"
		}},
		{name: "same endpoints", mutate: func(plan *models.EVMSweepNativePlan) {
			plan.DestinationAddress = plan.SourceAddress
		}},
		{name: "broken transfer equation", mutate: func(plan *models.EVMSweepNativePlan) {
			plan.AmountAtomic = ledger.MustParseExactAmount("1")
		}},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			candidate := valid
			candidate.ID = uuid.New()
			testCase.mutate(&candidate)
			err := fixture.db.Omit(clause.Associations).Create(&candidate).Error
			if code := postgresCode(err); code != "23514" {
				t.Fatalf("invalid native plan error = %T %v (SQLSTATE %q)", err, err, code)
			}
		})
	}

	var count int64
	if err := fixture.db.Model(&models.EVMSweepNativePlan{}).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("invalid native plan count = %d, %v", count, err)
	}
	if err := fixture.db.Omit(clause.Associations).Create(&valid).Error; err != nil {
		t.Fatalf("create valid native transfer plan: %v", err)
	}
}

func TestEVMSweepNativePlanMigrationEnforcesIdentityAndImmutability(t *testing.T) {
	fixture := newNativePlanMigrationFixture(t)
	plan := newValidNativePlanForMigrationTest(fixture)
	if err := fixture.db.Omit(clause.Associations).Create(&plan).Error; err != nil {
		t.Fatalf("create native plan: %v", err)
	}

	duplicate := plan
	duplicate.ID = uuid.New()
	err := fixture.db.Omit(clause.Associations).Create(&duplicate).Error
	var postgresError *pgconn.PgError
	if !errors.As(err, &postgresError) || postgresError.Code != "23505" ||
		postgresError.ConstraintName != "uq_evm_sweep_native_plans_observation" {
		t.Fatalf("duplicate item plan error = %T %v", err, err)
	}

	err = fixture.db.Model(&models.EVMSweepNativePlan{}).
		Where("id = ?", plan.ID).Update("fee_provider", "other-rpc").Error
	if code := postgresCode(err); code != "55000" {
		t.Fatalf("native plan update error = %T %v (SQLSTATE %q)", err, err, code)
	}
	err = fixture.db.Delete(&models.EVMSweepNativePlan{}, "id = ?", plan.ID).Error
	if code := postgresCode(err); code != "55000" {
		t.Fatalf("native plan delete error = %T %v (SQLSTATE %q)", err, err, code)
	}

	var count int64
	if err := fixture.db.Model(&models.EVMSweepNativePlan{}).
		Where("id = ?", plan.ID).Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("immutable native plan count = %d, %v", count, err)
	}
}

func TestEVMSweepNativePlanDownGuard(t *testing.T) {
	t.Run("enabled capability", func(t *testing.T) {
		db := testutil.NewPostgresDB(t)
		asset := seedOutboundAssetFixture(t, db)
		ensureSweepFixtureEnabled(t, db, asset)

		err := db.Transaction(func(tx *gorm.DB) error {
			return tx.Exec(evmSweepNativePlanDownBody(t)).Error
		})
		if code := postgresCode(err); code != "55000" ||
			!strings.Contains(err.Error(), "EVM sweep capability is enabled") {
			t.Fatalf("down with enabled capability = %T %v (SQLSTATE %q)", err, err, code)
		}
		if !evmSweepRelationExists(t, db, "evm_sweep_native_plans") {
			t.Fatal("refused native plan down removed the plan table")
		}
	})

	t.Run("retained plan", func(t *testing.T) {
		fixture := newNativePlanMigrationFixture(t)
		plan := newValidNativePlanForMigrationTest(fixture)
		if err := fixture.db.Omit(clause.Associations).Create(&plan).Error; err != nil {
			t.Fatalf("create retained native plan: %v", err)
		}
		disableSweepFixture(t, fixture.db, fixture.asset)

		err := fixture.db.Transaction(func(tx *gorm.DB) error {
			return tx.Exec(evmSweepNativePlanDownBody(t)).Error
		})
		if code := postgresCode(err); code != "55000" ||
			!strings.Contains(err.Error(), "native sweep plan evidence exists") {
			t.Fatalf("down with retained plan = %T %v (SQLSTATE %q)", err, err, code)
		}
		if !evmSweepRelationExists(t, fixture.db, "evm_sweep_native_plans") {
			t.Fatal("refused native plan down removed retained evidence")
		}
	})

	t.Run("retained observation without plan", func(t *testing.T) {
		fixture := newNativePlanMigrationFixture(t)
		disableSweepFixture(t, fixture.db, fixture.asset)

		if err := fixture.db.Transaction(func(tx *gorm.DB) error {
			return tx.Exec(evmSweepNativePlanDownBody(t)).Error
		}); err != nil {
			t.Fatalf("down with observation but no plan: %v", err)
		}
		if evmSweepRelationExists(t, fixture.db, "evm_sweep_native_plans") {
			t.Fatal("successful native plan down retained the plan table")
		}
		if !evmSweepRelationExists(t, fixture.db, "evm_sweep_balance_observations") {
			t.Fatal("native plan down removed migration 19 observation evidence")
		}
		for _, constraint := range []string{
			"uq_evm_sweep_items_id_network_asset",
			"uq_evm_sweep_balance_observations_id_item_network",
		} {
			if evmSweepConstraintExists(t, fixture.db, constraint) {
				t.Fatalf("successful native plan down retained candidate key %s", constraint)
			}
		}
	})
}

func newNativePlanMigrationFixture(t *testing.T) nativePlanMigrationFixture {
	t.Helper()
	fixture := newNativeObservationFixture(t, "1")
	node := &fakeNativeBalanceNode{
		chainID: big.NewInt(8453), balance: big.NewInt(1_000_000_000_000_000_000),
	}
	observation, _, err := fixture.store.ObserveNativeBalance(
		context.Background(), fixture.item.ID,
		nativeObservationNetwork(t, fixture, "primary-rpc", node),
	)
	if err != nil {
		t.Fatalf("create native plan observation: %v", err)
	}
	var session models.EVMSweepSession
	if err := fixture.db.Where("id = ?", fixture.item.SessionID).Take(&session).Error; err != nil {
		t.Fatalf("load native plan session: %v", err)
	}
	return nativePlanMigrationFixture{
		nativeObservationFixture: fixture, observation: observation, session: session,
	}
}

func newValidNativePlanForMigrationTest(fixture nativePlanMigrationFixture) models.EVMSweepNativePlan {
	plannedAt := time.Now().UTC().Truncate(time.Microsecond)
	quoteStartedAt := plannedAt.Add(-time.Second)
	return models.EVMSweepNativePlan{
		ID: fixture.observation.ID, EVMSweepItemID: fixture.item.ID,
		BalanceObservationID: fixture.observation.ID,
		BlockchainID:         fixture.asset.BlockchainID, ChainAssetID: fixture.asset.NativeAssetID,
		Outcome:            models.EVMSweepNativePlanOutcomeTransfer,
		SourceAddress:      strings.ToLower(*fixture.wallet.Address),
		DestinationAddress: sweepTreasuryAddress, EIP155ChainID: models.EIP155Fence(8453),
		SweepPolicyDigest:        fixture.session.SweepPolicyDigest,
		BalanceCeilingAtomic:     ledger.MustParseExactAmount("1000000000000000000"),
		MinimumSweepAmountAtomic: ledger.MustParseExactAmount("10000000000000000"),
		RetainAmountAtomic:       ledger.MustParseExactAmount("10000000000000000"),
		FeePolicy:                "normal", FeeMode: models.EVMSweepFeeModeLegacy,
		FeePolicyDigest:          "sha256:" + strings.Repeat("a", 64),
		FeeProvider:              "primary-rpc",
		FeeObservedBlockPosition: fixture.block.Position,
		FeeObservedBlockHash:     strings.ToLower(*fixture.block.BlockHash),
		FeeObservedBaseFeeAtomic: ledger.ExactAmount{},
		GasLimit:                 21000,
		LegacyGasPriceAtomic:     ledger.MustParseExactAmount("1000000000"),
		MaxPriorityFeeAtomic:     ledger.ExactAmount{}, MaxFeePerGasAtomic: ledger.ExactAmount{},
		MaximumFeeAtomic:  ledger.MustParseExactAmount("21000000000000"),
		AmountAtomic:      ledger.MustParseExactAmount("989979000000000000"),
		PlanGeneration:    1,
		FeeQuoteStartedAt: &quoteStartedAt,
		PlannedAt:         plannedAt,
	}
}

func assertNativePlanConstraintColumns(
	t *testing.T,
	db *gorm.DB,
	constraint string,
	want string,
) {
	t.Helper()
	var got string
	result := db.Raw(`
		SELECT string_agg(attribute.attname, ',' ORDER BY key.ordinality)
		  FROM pg_constraint AS definition
		 CROSS JOIN LATERAL unnest(definition.conkey)
		       WITH ORDINALITY AS key(attnum, ordinality)
		  JOIN pg_attribute AS attribute
		    ON attribute.attrelid = definition.conrelid
		   AND attribute.attnum = key.attnum
		 WHERE definition.conname = ?
	`, constraint).Scan(&got)
	if result.Error != nil || result.RowsAffected != 1 || got != want {
		t.Fatalf("constraint %s columns = %q, want %q (rows=%d err=%v)",
			constraint, got, want, result.RowsAffected, result.Error)
	}
}

func evmSweepNativePlanDownBody(t *testing.T) string {
	t.Helper()
	return testutil.ConcatenatedDownMigrationsFrom(t, 20)
}

func postgresCode(err error) string {
	var postgresError *pgconn.PgError
	if errors.As(err, &postgresError) {
		return postgresError.Code
	}
	return ""
}
