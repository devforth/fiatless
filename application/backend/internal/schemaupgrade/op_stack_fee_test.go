package schemaupgrade

import (
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"fiatless/internal/testutil"
)

const opStackFeeSlug = "_an_op_stack_fee_overrun_is_recorded_not_refused."

// Found by slug, so a renumbering at merge cannot orphan the test.
func opStackFeeMigration(t *testing.T, direction string) (string, int) {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(testutil.MigrationsDir(t), "*"+opStackFeeSlug+direction+".sql"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("the OP-stack fee %s migration: %v %v", direction, matches, err)
	}
	name := filepath.Base(matches[0])
	version, err := strconv.Atoi(name[:strings.Index(name, "_")])
	if err != nil {
		t.Fatal(err)
	}
	return name, version
}

// Only an EVM fee mode holds an L1 fee, and it is a whole, finite, non-negative uint256.
func TestARollupFeeIsAWholeEVMAmount(t *testing.T) {
	t.Cleanup(startPostgres(t))
	db := testutil.NewPostgresDB(t)
	for _, constraint := range []string{"ck_evm_sweep_native_plans_rollup_fee", "ck_evm_sweep_erc20_plan_legs_rollup_fee"} {
		var definition string
		if err := db.Raw(`SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname = ?`,
			constraint).Scan(&definition).Error; err != nil || !strings.HasPrefix(definition, "CHECK ") {
			t.Fatalf("%s = %q, %v; want a CHECK", constraint, definition, err)
		}
		for _, test := range []struct {
			rollup, mode string
			admitted     bool
		}{
			{"0", "tron_resource", true}, {"0", "none", true}, {"5", "eip1559", true}, {"5", "legacy", true},
			{"5", "tron_resource", false}, {"5", "solana_lamports", false}, {"5", "xrpl_drops", false},
			{"-1", "eip1559", false}, {"1.5", "eip1559", false}, {"NaN", "eip1559", false},
			{"115792089237316195423570985008687907853269984665640564039457584007913129639936", "eip1559", false},
		} {
			// NULL admits a row, so only a definite FALSE is a refusal.
			var refused bool
			if err := db.Raw(`SELECT COALESCE(NOT `+strings.TrimPrefix(definition, "CHECK ")+`, FALSE)
				  FROM (SELECT ?::numeric AS rollup_fee_atomic, ?::varchar AS fee_mode) AS row`,
				test.rollup, test.mode).Scan(&refused).Error; err != nil {
				t.Fatalf("%s on %s/%s: %v", constraint, test.rollup, test.mode, err)
			}
			if refused == test.admitted {
				t.Errorf("%s refused %s on %s: %v, want %v", constraint, test.rollup, test.mode, refused, !test.admitted)
			}
		}
	}
}

// An EVM leg's maximum is its gas at its price plus the L1 fee it holds, no more and no less.
func TestAnEVMLegsMaximumIsItsGasAndItsRollupFee(t *testing.T) {
	t.Cleanup(startPostgres(t))
	db := testutil.NewPostgresDB(t)
	for _, constraint := range []string{"ck_evm_sweep_native_plans_fee_shape", "ck_evm_sweep_erc20_plan_legs_fee_shape"} {
		var definition string
		if err := db.Raw(`SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname = ?`,
			constraint).Scan(&definition).Error; err != nil || !strings.HasPrefix(definition, "CHECK ") {
			t.Fatalf("%s = %q, %v; want a CHECK", constraint, definition, err)
		}
		// 21,000 gas at 10 wei, and 7 wei of L1 fee.
		for _, test := range []struct {
			mode, legacy, tip, cap, maximum string
			admitted                        bool
		}{
			{"legacy", "10", "0", "0", "210007", true}, {"legacy", "10", "0", "0", "210000", false},
			{"legacy", "10", "0", "0", "210008", false},
			{"eip1559", "0", "5", "10", "210007", true}, {"eip1559", "0", "5", "10", "210000", false},
			{"eip1559", "0", "5", "10", "210008", false},
		} {
			var refused bool
			if err := db.Raw(`SELECT COALESCE(NOT `+strings.TrimPrefix(definition, "CHECK ")+`, FALSE)
				  FROM (SELECT ?::varchar AS fee_mode, 'normal'::varchar AS fee_policy, 'rpc'::varchar AS fee_provider,
				               'sha256:'||repeat('a', 64) AS fee_policy_digest, 1::bigint AS fee_observed_block_position,
				               '0x'||repeat('b', 64) AS fee_observed_block_hash, 0::numeric AS fee_observed_base_fee_atomic,
				               21000::bigint AS gas_limit, ?::numeric AS legacy_gas_price_atomic,
				               ?::numeric AS max_priority_fee_atomic, ?::numeric AS max_fee_per_gas_atomic,
				               ?::numeric AS maximum_fee_atomic, 7::numeric AS rollup_fee_atomic) AS row`,
				test.mode, test.legacy, test.tip, test.cap, test.maximum).Scan(&refused).Error; err != nil {
				t.Fatalf("%s on %s/%s: %v", constraint, test.mode, test.maximum, err)
			}
			if refused == test.admitted {
				t.Errorf("%s refused a %s maximum of %s: %v, want %v",
					constraint, test.mode, test.maximum, refused, !test.admitted)
			}
		}
	}
}

// prove-reversible cannot see this: its up-one re-applies the version before the dump.
func TestOPStackFeeRollbackRestoresEachPriorDefinition(t *testing.T) {
	up, version := opStackFeeMigration(t, "up")
	down, _ := opStackFeeMigration(t, "down")
	upText, downText := migrationText(t, up), migrationText(t, down)
	earlier := upMigrationsBefore(t, version)
	prior := func(find func(string) string) (string, string) {
		for index := len(earlier) - 1; index >= 0; index-- {
			if found := find(migrationText(t, earlier[index])); found != "" {
				return found, earlier[index]
			}
		}
		return "", ""
	}
	for _, name := range []string{
		"protect_withdrawal_reservation", "validate_project_asset_posting_reference",
		"protect_evm_sweep_fee_settlement", "protect_evm_sweep_fee_reservation",
	} {
		before, from := prior(func(text string) string { return functionDefinition(t, text, name) })
		if before == "" {
			t.Fatalf("no migration before %s defines public.%s", up, name)
		}
		if functionDefinition(t, upText, name) == before {
			t.Errorf("%s restates public.%s without changing it", up, name)
		}
		if restored := functionDefinition(t, downText, name); restored != before {
			t.Errorf("the rollback does not restore public.%s as %s left it:\n%s", name, from, restored)
		}
	}
	for _, name := range []string{
		"ck_evm_sweep_native_plans_fee_shape", "ck_evm_sweep_erc20_plan_legs_fee_shape", "ck_treasury_incidents_kind",
	} {
		before, from := prior(func(text string) string { return checkDefinition(t, text, name) })
		if before == "" {
			t.Fatalf("no migration before %s declares %s", up, name)
		}
		if checkDefinition(t, upText, name) == before {
			t.Errorf("%s restates %s without changing it", up, name)
		}
		if restored := checkDefinition(t, downText, name); restored != before {
			t.Errorf("the rollback restores %s as\n%s\nwant %s's\n%s", name, restored, from, before)
		}
	}
	for _, table := range []string{"evm_sweep_native_plans", "evm_sweep_erc20_plan_legs"} {
		for _, dropped := range []string{
			"ALTER TABLE public." + table + "\n    DROP CONSTRAINT ck_" + table + "_rollup_fee;",
			"ALTER TABLE public." + table + "\n    DROP COLUMN rollup_fee_atomic;",
		} {
			if !strings.Contains(downText, dropped) {
				t.Errorf("the rollback leaves behind what %q drops", dropped)
			}
		}
	}
}
