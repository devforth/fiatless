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
