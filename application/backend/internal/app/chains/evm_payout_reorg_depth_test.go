package chains

import (
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// Payouts and sweep top-ups read nonce evidence below the depth the scanner follows, configured or defaulted.
func TestTheMoneyLanesReadNonceEvidenceBelowTheScannersReorgDepth(t *testing.T) {
	for name, tc := range map[string]struct {
		configured string
		want       uint64
	}{
		"the default":     {want: 128},
		"a configured 37": {configured: "37", want: 37},
	} {
		t.Run(name, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			addEVMNetwork(t, addedChainID, evmCompositionNodeFor(t, addedChainID), addedFeeLimits)
			environment := map[string]string{"EVM_OUTBOUND_ENABLED": "true"}
			if tc.configured != "" {
				environment["EVM_MAX_REORG_DEPTH"] = tc.configured
			}
			chain, err := provisionEVMChain(t, db, "", environment)
			if err != nil {
				t.Fatalf("provision the added network: %v", err)
			}
			if chain.withdrawalWorker == nil {
				t.Fatal("composed no payout lane")
			}
			if depth := chain.withdrawalWorker.ReorgDepth(); depth != tc.want {
				t.Fatalf("the payout lane reads nonce evidence below %d, want the scanner's %d", depth, tc.want)
			}
			if chain.sweepWorker == nil {
				t.Fatal("composed no sweep lane")
			}
			if depth := chain.sweepWorker.ReorgDepth(); depth != tc.want {
				t.Fatalf("the sweep lane adopts a treasury nonce below %d, want the scanner's %d", depth, tc.want)
			}
		})
	}
}
