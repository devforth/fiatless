package chains

import (
	"context"
	"strings"
	"testing"

	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/evmsweep"
	"fiatless/internal/models"
	"fiatless/internal/ops"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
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

	// And with no canonical runtime at all this process composes nothing, so it
	// is refused outright — XRPL has no other ingestion path, so starting would
	// mean recording no deposit while looking healthy — and advertises nothing
	// whatever the configuration says.
	bare := &xrplChain{cfg: xrplConfig{Mode: config.ModeTestnet}}
	err := bare.Provision(context.Background())
	if err == nil {
		t.Fatal("an XRPL chain started with no ingestion path at all")
	}
	if !strings.Contains(err.Error(), "XRPL_CANONICAL_ENABLED") {
		t.Fatalf("refused with %q, which does not name the setting to change", err)
	}
	if capabilities := bare.PublicAssetCapabilities(); len(capabilities) != 0 {
		t.Fatalf("an unprovisioned XRPL chain advertised %#v", capabilities)
	}
}

// TestXRPLIssuedSweepStaysFalseWithAComposedLane is the case the test above
// cannot make: it asserts issued sweeping is false while sweeping is OFF, which
// any chain satisfies by publishing nothing.
//
// The question that matters is what a chain with a WORKING consolidation lane
// says about an issued currency. XRPL sweeping consolidates XRP: an IOU balance
// is a trust-line position, and moving one requires the destination to hold a
// trust line for that exact currency and issuer. The lane has no such path, and
// XRPLProfile refuses an issued asset key in a sweep policy at construction, so
// there is no configuration in which this can legitimately become true today.
//
// Publishing it would tell a merchant their IOU balances are being swept to
// treasury while they accumulate in deposit accounts indefinitely.
func TestXRPLIssuedSweepStaysFalseWithAComposedLane(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	chain := provisionedXRPLChainWithNativePolicy(t, db, xrplSweepTestNode(t),
		map[string]string{"XRPL_SWEEP_ENABLED": "true"})

	// The POSITIVE control. If no lane composed, every assertion below passes for
	// the wrong reason — which is exactly how the existing coverage stops short.
	native := capabilityFor(t, chain, models.AssetStandardNative)
	if !native.SweepEnabled {
		// FATAL, not SKIP. A skip here would mean the issued assertions below
		// stopped running the moment the lane stopped composing, and reported
		// success while doing it — the precise shape of guard this codebase has
		// been bitten by before. If this configuration ever stops composing a
		// lane, that is the news.
		t.Fatalf("XRPL_SWEEP_ENABLED=true composed no consolidation lane "+
			"(worker=%v), so the issued assertions below would prove nothing",
			chain.sweepWorker != nil)
	}
	if len(native.SweepAssetKeys) == 0 {
		t.Fatal("the native sweep capability names no policy asset key")
	}

	issued := capabilityFor(t, chain, models.AssetStandardXRPLIssued)
	if issued.SweepEnabled {
		t.Error("XRPL advertised consolidation for an issued currency. Moving an IOU " +
			"requires a trust line on the destination and the lane has no such path, " +
			"so the balances would accumulate in deposit accounts while the merchant " +
			"was told they were swept.")
	}
	for _, key := range issued.SweepAssetKeys {
		if key != "native" {
			t.Errorf("the issued capability names sweep asset key %q; XRPL sweeping "+
				"consolidates XRP only", key)
		}
	}
}

// provisionedXRPLChainWithNativePolicy boots, enters the native sweep policy
// through the operator's door, and boots again: policies are read at startup.
func provisionedXRPLChainWithNativePolicy(
	t *testing.T, db *gorm.DB, nodeURL string, overrides map[string]string,
) *xrplChain {
	t.Helper()
	provisionedXRPLChain(t, db, nodeURL, overrides)
	var native struct {
		ID uuid.UUID `gorm:"column:id"`
	}
	if err := db.Raw(`SELECT id FROM chain_assets WHERE blockchain_id = ? AND standard = 'native'`,
		constants.GetXRPLBlockchainID(models.XRPLTestnet)).Scan(&native).Error; err != nil {
		t.Fatalf("find the XRP asset: %v", err)
	}
	if _, err := ops.SetSweepPolicy(context.Background(), db, ops.SetSweepPolicyRequest{
		ChainAssetID: native.ID, MinimumSweepAmount: "0.000001", RetainAmount: "0.5",
		Operator: "xrpl-test", Reason: "fixture",
	}, evmsweep.ValidateEnteredPolicy); err != nil {
		t.Fatalf("enter the XRP sweep policy: %v", err)
	}
	return provisionedXRPLChain(t, db, nodeURL, overrides)
}

// TestAComposedLaneWithNoPolicyYetStillStarts: the default since migration 33.
// The API store refused it once, which crash-looped the whole backend.
func TestAComposedLaneWithNoPolicyYetStillStarts(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	chain := provisionedXRPLChain(t, db, xrplSweepTestNode(t),
		map[string]string{"XRPL_SWEEP_ENABLED": "true"})
	if chain.sweepWorker == nil {
		t.Fatal("XRPL_SWEEP_ENABLED=true composed no lane, so this proves nothing")
	}

	networkID := constants.GetXRPLBlockchainID(models.XRPLTestnet)
	store, err := repositories.NewSQLExternalAPIStore(
		db, []uuid.UUID{networkID}, nil, chain.PublicAssetCapabilities())
	if err != nil {
		t.Fatalf("the API store refused a lane with no sweep policy: %v", err)
	}
	listed, err := store.ListAssets(context.Background(), repositories.AssetListQuery{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	deposits := 0
	for _, asset := range listed {
		if asset.NetworkID != networkID {
			continue
		}
		if asset.DepositEnabled {
			deposits++
		}
		if asset.SweepEnabled {
			t.Errorf("%s advertises a sweep no policy allows", asset.AssetKey)
		}
	}
	if deposits == 0 {
		t.Fatal("no XRPL asset takes deposits, so the store never applied the capability")
	}

	// No policy is no work: every sweep tick idles instead of failing.
	ran := 0
	for _, task := range chain.Tasks() {
		if !strings.Contains(task.Name, "-sweep-") {
			continue
		}
		ran++
		if err := task.Do(context.Background()); err != nil {
			t.Errorf("%s failed with no policy: %v", task.Name, err)
		}
	}
	if ran == 0 {
		t.Fatal("the composed lane scheduled no sweep task")
	}
}
