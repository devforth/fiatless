package runtime

import (
	"testing"

	chainsolana "github.com/devforth/fiatless/application/backend/internal/chainsync/solana"
	chainxrpl "github.com/devforth/fiatless/application/backend/internal/chainsync/xrpl"
)

// The foreground budget's two halves meet only here: a family source whose method misses this interface is read
// under the default.
func TestEachFamilySourceThatNamesItsForegroundBudgetIsReadUnderIt(t *testing.T) {
	for _, test := range []struct {
		source  any
		refusal string
	}{
		{&chainxrpl.Source{}, chainxrpl.LedgerTooLarge},
		{&chainsolana.RPCSource{}, chainsolana.NodeResponseTooLarge},
	} {
		named, ok := test.source.(foregroundBudgeted)
		if !ok {
			t.Errorf("%T names no foreground budget the runtime reads", test.source)
			continue
		}
		if weight, refusal := named.ForegroundBudget(); weight <= 0 || refusal != test.refusal {
			t.Errorf("%T names %d as %q, want a budget refused as %q", test.source, weight, refusal, test.refusal)
		}
	}
}
