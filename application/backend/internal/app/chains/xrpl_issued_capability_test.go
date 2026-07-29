package chains

import (
	"context"
	"testing"

	"fiatless/internal/config"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
)

// TestXRPLProvisionAdvertisesExactlyTheComposedLanes.
//
// This replaced a test that assigned `bundle: &xrplruntime.Bundle{}` and
// `withdrawalWorker: &xrploutbound.Worker{}` into the struct. That checked the
// MAPPING from composed state to published capability and nothing else: an
// injected pointer proves the type compiles, not that any startup ever produces
// one, and the goal document rejects it for exactly that reason. Both halves
// here run the real envconfig -> Init -> Provision sequence against a real
// database and a real node.
//
// The two directions it fixes are both silent. A missing capability makes every
// deposit wallet and every withdrawal for that standard refused however the
// operator configured the asset, with nothing in the logs saying which layer
// said no. An extra one admits money no lane in this process can move.
func TestXRPLProvisionAdvertisesExactlyTheComposedLanes(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	nodeURL := xrplSweepTestNode(t)

	// ── Positive: outbound composed ─────────────────────────────────────────
	composed := provisionedXRPLChain(t, db, nodeURL, nil)
	if composed.withdrawalWorker == nil {
		t.Fatal("XRPL_OUTBOUND_ENABLED=true composed no withdrawal worker")
	}
	native := capabilityFor(t, composed, models.AssetStandardNative)
	if !native.DepositEnabled || !native.WithdrawalEnabled {
		t.Fatalf("native capability = %#v, want deposit and withdrawal", native)
	}
	// The XRPL decoder reads RippleState deltas and xrploutbound's claim query
	// admits asset.standard = 'xrpl_issued', so a composed lane pays an IOU out
	// exactly as it pays XRP.
	issued := capabilityFor(t, composed, models.AssetStandardXRPLIssued)
	if !issued.WithdrawalEnabled {
		t.Fatal("a composed XRPL outbound lane advertised no issued withdrawal")
	}
	// But an issued DEPOSIT needs a trust line on the deposit wallet, and nothing
	// in this process creates one — see R7. Advertising it promises an address
	// guaranteed to reject the payment.
	if issued.DepositEnabled {
		t.Fatal("XRPL advertised an issued deposit with no trust-line activation path")
	}
	// Sweeping was never switched on, so neither standard may claim it.
	if native.SweepEnabled || issued.SweepEnabled {
		t.Fatalf("XRPL advertised consolidation with no composed lane: %#v %#v",
			native, issued)
	}
}

// TestXRPLProvisionWithoutAnOutboundLaneAdvertisesNoWithdrawal is the negative
// half, through the same real composition: one environment variable changes and
// the published capability has to follow.
func TestXRPLProvisionWithoutAnOutboundLaneAdvertisesNoWithdrawal(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	nodeURL := xrplSweepTestNode(t)

	depositOnly := provisionedXRPLChain(t, db, nodeURL, map[string]string{
		"XRPL_OUTBOUND_ENABLED": "false",
	})
	if depositOnly.withdrawalWorker != nil {
		t.Fatal("a deposit-only deployment composed a withdrawal worker")
	}
	for _, capability := range depositOnly.PublicAssetCapabilities() {
		if capability.WithdrawalEnabled {
			t.Fatalf("%s advertised a withdrawal lane this process did not compose",
				capability.Standard)
		}
	}
	// Deposits keep working: this is the shape the mainnet containment refusals
	// leave behind, and a chain that stopped taking deposits because it cannot
	// pay out would be a much larger outage than the one being contained.
	if native := capabilityFor(t, depositOnly, models.AssetStandardNative); !native.DepositEnabled {
		t.Fatal("a deposit-only XRPL runtime refused its own deposits")
	}

	// And with no canonical runtime at all this process composed nothing, so it
	// advertises nothing whatever the configuration says.
	bare := &xrplChain{cfg: xrplConfig{Mode: config.ModeTestnet}}
	if err := bare.Provision(context.Background()); err != nil {
		t.Fatalf("provisioning a disabled XRPL runtime: %v", err)
	}
	if capabilities := bare.PublicAssetCapabilities(); len(capabilities) != 0 {
		t.Fatalf("an unprovisioned XRPL chain advertised %#v", capabilities)
	}
}
