package chains

import (
	"testing"

	"fiatless/internal/config"
	"fiatless/internal/models"

	xrplruntime "fiatless/internal/chainsync/xrpl/runtime"
	"fiatless/internal/xrploutbound"
)

// TestXRPLAdvertisesIssuedCurrenciesExactlyAsFarAsTheLaneReaches.
//
// This used to be deposit-only-and-native-only, correctly: the decoder emitted
// XRP effects alone and xrploutbound's claim query admitted asset.standard =
// 'native'. Both halves now handle 'xrpl_issued', so the capability follows the
// lane.
//
// The direction that matters is the one that would be silent. Admission ANDs
// this capability with the database flag and CreateQueuedWithdrawal is the only
// writer of withdrawals rows, so an xrpl_issued capability that is missing here
// makes every issued deposit wallet and every issued withdrawal refused however
// the operator configured the asset — with nothing in the logs saying which of
// the two layers said no.
//
// SCOPE, stated because the goal document is strict about it: this injects a
// bundle and a worker, so it checks the MAPPING from composed state to
// published capability and nothing else. It is not a reachability proof, and
// must not be read as one — the composition that decides whether those pointers
// are ever non-nil on XRPL is covered by
// TestMainnetOutboundContainmentRefusals and by the real-Provision tests in
// this package.
func TestXRPLAdvertisesIssuedCurrenciesExactlyAsFarAsTheLaneReaches(t *testing.T) {
	depositOnly := &xrplChain{
		cfg: xrplConfig{Mode: config.ModeTestnet}, bundle: &xrplruntime.Bundle{},
	}
	issued := func(chain *xrplChain) (found bool, deposit, withdrawal bool) {
		t.Helper()
		for _, capability := range chain.PublicAssetCapabilities() {
			if capability.Standard == models.AssetStandardXRPLIssued {
				return true, capability.DepositEnabled, capability.WithdrawalEnabled
			}
		}
		return false, false, false
	}

	found, deposit, withdrawal := issued(depositOnly)
	if !found {
		t.Fatal("XRPL advertised no issued-currency capability; every issued deposit wallet would be refused")
	}
	if !deposit {
		t.Fatal("a provisioned XRPL runtime decodes trust-line deltas, so it can take issued deposits")
	}
	if withdrawal {
		t.Fatal("XRPL advertised issued withdrawals with no composed worker; nothing would claim them")
	}

	composed := &xrplChain{
		cfg: xrplConfig{Mode: config.ModeTestnet}, bundle: &xrplruntime.Bundle{},
		withdrawalWorker: &xrploutbound.Worker{},
	}
	if _, _, withdrawal = issued(composed); !withdrawal {
		t.Fatal("XRPL refused its own composed issued-withdrawal lane")
	}

	// Containment is unchanged: with no bundle this process composed nothing and
	// must advertise nothing, whatever the configuration says.
	bare := &xrplChain{cfg: xrplConfig{Mode: config.ModeTestnet}}
	if capabilities := bare.PublicAssetCapabilities(); len(capabilities) != 0 {
		t.Fatalf("an unprovisioned XRPL chain advertised %#v", capabilities)
	}
}
