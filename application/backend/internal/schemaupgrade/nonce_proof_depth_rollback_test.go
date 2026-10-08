package schemaupgrade

import (
	"strconv"
	"strings"
	"testing"
)

const (
	nonceProofDepthSlug = "_a_nonce_is_proven_taken_below_the_followed_reorg_depth"
	nonceDriftSlug      = "_a_treasury_nonce_the_gateway_did_not_allocate_waits"
)

// prove-reversible cannot see this: its up-one re-applies the version before the dump.
func TestTheNonceProofDepthRollbackRestoresEachPriorDefinition(t *testing.T) {
	up, down := migrationBySlug(t, nonceProofDepthSlug, "up"), migrationBySlug(t, nonceProofDepthSlug, "down")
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
	// The insert guard stays version 53's: a proof is recorded at a confirmed block and counts once it sinks.
	for _, name := range []string{"protect_evm_nonce_allocation"} {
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
	if functionDefinition(t, upText, "guard_evm_nonce_consumption_proof") != "" ||
		functionDefinition(t, downText, "guard_evm_nonce_consumption_proof") != "" {
		t.Error("the proof's insert guard moved off the confirmed block: a full node keeps no state below the depth")
	}
	const kinds = "ck_treasury_incidents_kind"
	before, from := prior(func(text string) string { return checkDefinition(t, text, kinds) })
	if before == "" || checkDefinition(t, upText, kinds) == before {
		t.Fatalf("%s does not change %s from %s", up, kinds, from)
	}
	if restored := checkDefinition(t, downText, kinds); restored != before {
		t.Errorf("the rollback restores %s as\n%s\nwant %s's\n%s", kinds, restored, from, before)
	}
	for _, dropped := range []string{
		"DROP FUNCTION public.evm_payout_nonce_consumed_elsewhere(", "DROP FUNCTION public.evm_nonce_proof_position(",
		"DROP COLUMN followed_reorg_depth;", "DROP CONSTRAINT ck_evm_nonce_consumption_proofs_depth;",
	} {
		if !strings.Contains(downText, dropped) {
			t.Errorf("the rollback leaves behind what %q drops", dropped)
		}
	}
}

func TestTheNonceDriftRollbackDropsWhatItAdded(t *testing.T) {
	downText := migrationText(t, migrationBySlug(t, nonceDriftSlug, "down"))
	for _, dropped := range []string{
		"DROP TABLE public.evm_treasury_nonce_drifts;", "DROP TABLE public.evm_nonce_gap_fills;",
		"DROP FUNCTION public.guard_evm_nonce_gap_fill();",
	} {
		if !strings.Contains(downText, dropped) {
			t.Errorf("the rollback leaves behind what %q drops", dropped)
		}
	}
}
