package chains

import (
	"context"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/constants"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/sweeps"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

func TestXRPLProvisionAdvertisesExactlyTheComposedLanes(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	nodeURL := xrplSweepTestNode(t)

	composed := provisionedXRPLChain(t, db, nodeURL, nil)
	if composed.withdrawalWorker == nil {
		t.Fatal("XRPL_OUTBOUND_ENABLED=true composed no withdrawal worker")
	}
	native := capabilityFor(t, composed, models.AssetStandardNative)
	if !native.DepositEnabled || !native.WithdrawalEnabled {
		t.Fatalf("native capability = %#v, want deposit and withdrawal", native)
	}
	issued := capabilityFor(t, composed, models.AssetStandardXRPLIssued)
	if !issued.WithdrawalEnabled {
		t.Fatal("a composed XRPL outbound lane advertised no issued withdrawal")
	}
	if issued.DepositEnabled {
		t.Fatal("XRPL advertised an issued deposit with no trust-line activation path")
	}
	// OPS-1: the lane composes with no setting; an IOU is never swept.
	if composed.sweepWorker == nil || !native.SweepEnabled || issued.SweepEnabled {
		t.Fatalf("XRPL composed sweeping=%t and advertised %#v %#v, want XRP's sweeping alone",
			composed.sweepWorker != nil, native, issued)
	}
}

func TestXRPLProvisionWithoutAnOutboundLaneAdvertisesNoWithdrawal(t *testing.T) {
	t.Parallel()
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
	if native := capabilityFor(t, depositOnly, models.AssetStandardNative); !native.DepositEnabled {
		t.Fatal("a deposit-only XRPL runtime refused its own deposits")
	}

	bare := &xrplChain{cfg: xrplConfig{Mode: config.ModeTestnet}}
	if capabilities := bare.PublicAssetCapabilities(); len(capabilities) != 0 {
		t.Fatalf("an unprovisioned XRPL chain advertised %#v", capabilities)
	}
}

func TestXRPLIssuedSweepStaysFalseWithAComposedLane(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	chain := provisionedXRPLChainWithNativePolicy(t, db, xrplSweepTestNode(t),
		nil)

	native := capabilityFor(t, chain, models.AssetStandardNative)
	if !native.SweepEnabled {
		// Fatal, not Skip: a skip would silently stop the issued assertions below from running.
		t.Fatalf("XRPL composed no consolidation lane "+
			"(worker=%v), so the issued assertions below would prove nothing",
			chain.sweepWorker != nil)
	}
	if len(native.SweepAssetKeys()) == 0 {
		t.Fatal("the native sweep capability names no policy asset key")
	}

	issued := capabilityFor(t, chain, models.AssetStandardXRPLIssued)
	if issued.SweepEnabled {
		t.Error("XRPL advertised consolidation for an issued currency. Moving an IOU " +
			"requires a trust line on the destination and the lane has no such path, " +
			"so the balances would accumulate in deposit accounts while the merchant " +
			"was told they were swept.")
	}
	if issued.SweepAssetKeys != nil && len(issued.SweepAssetKeys()) > 0 {
		t.Errorf("the issued capability names sweep asset keys %v; XRPL sweeping consolidates XRP only",
			issued.SweepAssetKeys())
	}
	for _, key := range native.SweepAssetKeys() {
		if key != "native" {
			t.Errorf("the XRPL sweep capability names asset key %q; XRPL sweeping consolidates XRP only", key)
		}
	}
}

// Boots twice: policies are read at startup.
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
	}, sweeps.ValidateEnteredPolicy); err != nil {
		t.Fatalf("enter the XRP sweep policy: %v", err)
	}
	return provisionedXRPLChain(t, db, nodeURL, overrides)
}

// A person switched the native's default off on an earlier run: no restart turns it back on and nothing sweeps.
func TestAComposedLaneWithNoPolicyYetStillStarts(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	networkID := constants.GetXRPLBlockchainID(models.XRPLTestnet)
	provisionedXRPLChain(t, db, xrplSweepTestNode(t), nil)
	var native uuid.UUID
	if err := db.Raw(`SELECT id FROM chain_assets WHERE blockchain_id = ? AND standard = 'native'`, networkID).
		Row().Scan(&native); err != nil {
		t.Fatal(err)
	}
	if _, err := ops.RemoveSweepPolicy(context.Background(), db, ops.RemoveSweepPolicyRequest{
		ChainAssetID: native, Operator: "operator:test", Reason: "stop sweeping XRP",
	}); err != nil {
		t.Fatalf("switch the native's default off: %v", err)
	}
	chain := provisionedXRPLChain(t, db, xrplSweepTestNode(t), nil)
	if chain.sweepWorker == nil {
		t.Fatal("XRPL composed no lane, so this proves nothing")
	}
	var policies int64
	if err := db.Raw(`SELECT count(*) FROM chain_sweep_policies WHERE blockchain_id = ? AND enabled`, networkID).
		Scan(&policies).Error; err != nil || policies != 0 {
		t.Fatalf("the lane turned on %d policies over a person's off (%v)", policies, err)
	}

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
