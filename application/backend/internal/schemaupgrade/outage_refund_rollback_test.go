package schemaupgrade

import (
	"strconv"
	"strings"
	"testing"
)

const (
	outageRefundSlug = "_an_outage_spends_no_attempt_and_a_settled_top_up_frees_the_treasury"
	addressLaneView  = "VIEW public.active_evm_address_lanes AS"
)

// The view's whole statement in the text's last definition of it; "" when the text defines none.
func addressLaneViewDefinition(t *testing.T, text string) string {
	t.Helper()
	start := strings.LastIndex(text, addressLaneView)
	if start < 0 {
		return ""
	}
	end := strings.Index(text[start:], ";\n")
	if end < 0 {
		t.Fatal("active_evm_address_lanes never closes")
	}
	return text[start : start+end+2]
}

// prove-reversible cannot see this: its up-one re-applies the version before the dump.
func TestTheOutageRefundRollbackRestoresEachPriorDefinition(t *testing.T) {
	up, down := migrationBySlug(t, outageRefundSlug, "up"), migrationBySlug(t, outageRefundSlug, "down")
	version, err := strconv.Atoi(up[:strings.Index(up, "_")])
	if err != nil {
		t.Fatal(err)
	}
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
	objects := map[string]func(string) string{
		"active_evm_address_lanes": func(text string) string { return addressLaneViewDefinition(t, text) },
	}
	for _, name := range []string{"protect_outbound_reconciliation_case", "protect_evm_sweep_reconciliation_case"} {
		objects[name] = func(text string) string { return functionDefinition(t, text, name) }
	}
	for name, find := range objects {
		before, from := prior(find)
		if before == "" {
			t.Fatalf("no migration before %s defines public.%s", up, name)
		}
		if find(upText) == before {
			t.Errorf("%s restates public.%s without changing it", up, name)
		}
		if restored := find(downText); restored != before {
			t.Errorf("the rollback does not restore public.%s as %s left it:\n%s", name, from, restored)
		}
	}
}
