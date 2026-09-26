package schemaupgrade

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"fiatless/internal/testutil"
)

const consumedNonceSlug = "_a_fee_spike_spends_nothing_and_a_consumed_nonce_releases."

// Every object the repair restates; its rollback must bring back the definition in force before it.
var (
	consumedNonceFunctions = []string{
		"protect_outbound_reconciliation_case", "protect_evm_sweep_reconciliation_case",
		"validate_new_evm_sweep_broadcast_attempt", "protect_evm_nonce_allocation", "protect_withdrawal_reservation",
		"protect_evm_sweep_nonce_allocation", "protect_evm_sweep_fee_reservation",
		"protect_evm_sweep_item_pre_sign_lifecycle", "assert_evm_sweep_execution_parent_consistency",
	}
	consumedNonceChecks = []string{
		"ck_evm_nonce_allocations_lifecycle", "ck_evm_sweep_nonce_allocations_lifecycle",
		"ck_evm_sweep_fee_reservations_lifecycle", "ck_evm_sweep_reconciliation_resolution",
	}
	migrationVersion = regexp.MustCompile(`^(\d+)_.*\.up\.sql$`)
)

// Found by slug, so a renumbering at merge cannot orphan the test.
func consumedNonceMigration(t *testing.T, direction string) (string, int) {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(testutil.MigrationsDir(t), "*"+consumedNonceSlug+direction+".sql"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("the consumed-nonce %s migration: %v %v", direction, matches, err)
	}
	name := filepath.Base(matches[0])
	version, err := strconv.Atoi(name[:strings.Index(name, "_")])
	if err != nil {
		t.Fatal(err)
	}
	return name, version
}

// The up migrations below version, oldest first.
func upMigrationsBefore(t *testing.T, version int) []string {
	t.Helper()
	entries, err := os.ReadDir(testutil.MigrationsDir(t))
	if err != nil {
		t.Fatal(err)
	}
	type numbered struct {
		name    string
		version int
	}
	var ups []numbered
	for _, entry := range entries {
		match := migrationVersion.FindStringSubmatch(entry.Name())
		if match == nil {
			continue
		}
		number, _ := strconv.Atoi(match[1])
		if number < version {
			ups = append(ups, numbered{entry.Name(), number})
		}
	}
	sort.Slice(ups, func(i, j int) bool { return ups[i].version < ups[j].version })
	names := make([]string, 0, len(ups))
	for _, up := range ups {
		names = append(names, up.name)
	}
	return names
}

// The function's whole CREATE statement, spelled CREATE OR REPLACE; "" when the text defines none.
func functionDefinition(t *testing.T, text, name string) string {
	t.Helper()
	header := regexp.MustCompile(`(?m)^CREATE (OR REPLACE )?FUNCTION public\.` + name + `\(`)
	locations := header.FindAllStringIndex(text, -1)
	if len(locations) == 0 {
		return ""
	}
	start := locations[len(locations)-1][0]
	body := text[start:]
	open := regexp.MustCompile(`AS (\$[a-z_]*\$)`).FindStringSubmatchIndex(body)
	if open == nil {
		t.Fatalf("public.%s has no dollar-quoted body", name)
	}
	tag := body[open[2]:open[3]]
	closing := strings.Index(body[open[1]:], tag+";")
	if closing < 0 {
		t.Fatalf("public.%s never closes its %s body", name, tag)
	}
	definition := body[:open[1]+closing+len(tag)+1]
	return strings.Replace(definition, "CREATE FUNCTION", "CREATE OR REPLACE FUNCTION", 1)
}

// The CHECK expression of the text's last declaration of the constraint, whitespace collapsed.
func checkDefinition(t *testing.T, text, name string) string {
	t.Helper()
	start := max(strings.LastIndex(text, "CONSTRAINT "+name+" "), strings.LastIndex(text, "CONSTRAINT "+name+"\n"))
	if start < 0 {
		return ""
	}
	rest := text[start:]
	check := strings.Index(rest, "CHECK")
	if check < 0 {
		t.Fatalf("%s is not a CHECK", name)
	}
	open := check + strings.Index(rest[check:], "(")
	depth := 0
	for index := open; index < len(rest); index++ {
		switch rest[index] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return collapseSpace(rest[open : index+1])
			}
		}
	}
	t.Fatalf("%s never closes its CHECK", name)
	return ""
}

// prove-reversible cannot see this: its up-one re-applies the version before the dump.
func TestConsumedNonceRollbackRestoresEachPriorDefinition(t *testing.T) {
	up, version := consumedNonceMigration(t, "up")
	down, _ := consumedNonceMigration(t, "down")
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
	for _, name := range consumedNonceFunctions {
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
	for _, name := range consumedNonceChecks {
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
	for _, dropped := range []string{
		"DROP FUNCTION public.evm_nonce_consumed_elsewhere(", "DROP TABLE public.evm_nonce_consumption_proofs;",
		"DROP FUNCTION public.guard_evm_nonce_consumption_proof();", "DROP FUNCTION public.evm_confirmed_position(",
	} {
		if !strings.Contains(downText, dropped) {
			t.Errorf("the rollback leaves behind what %q drops", dropped)
		}
	}
}
