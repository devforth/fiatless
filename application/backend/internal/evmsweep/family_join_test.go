package evmsweep

import (
	"strings"
	"testing"
)

// A family missing from this inner join vanishes, and the drift finaliser then fails its sessions.
func TestFamilyJoinCoversEveryProfile(t *testing.T) {
	t.Parallel()
	clause := familyJoinSQL("family")
	for namespace, profile := range supportedProfiles {
		for _, required := range []string{
			"'" + namespace + "'",
			"'" + profile.ReferencePattern + "'",
			"'" + profile.ChainCodePattern + "'",
			"'" + profile.BurnAddress + "'",
		} {
			if !strings.Contains(clause, required) {
				t.Fatalf("the family join omits %s for %s", required, namespace)
			}
		}
	}
	if clause != familyJoinSQL("family") {
		t.Fatal("the family join is not deterministic")
	}
	if !strings.Contains(clause, "fold_case") {
		t.Fatal("the family join does not carry the address fold")
	}

	streams := familyStreamJoinSQL("stream_family", "stream_runtime")
	for _, profile := range supportedProfiles {
		if !strings.Contains(streams, "'"+profile.CheckpointStream+"'") {
			t.Fatalf("the stream join omits %q", profile.CheckpointStream)
		}
	}
}

func TestFamilyAddressExpressionMatchesTheProfiles(t *testing.T) {
	t.Parallel()
	expression := familyAddressExpression("family", "signer.main_address")
	if !strings.Contains(expression, "family.fold_case") ||
		!strings.Contains(expression, "lower(signer.main_address)") {
		t.Fatalf("the family address expression is not fold-conditional: %s", expression)
	}
	if !strings.Contains(expression, "ELSE signer.main_address") {
		t.Fatalf("the family address expression has no exact branch: %s", expression)
	}
}
