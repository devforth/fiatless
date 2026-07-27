package chains

import (
	"testing"

	"fiatless/internal/config"
	"fiatless/internal/models"
	"fiatless/internal/repositories"

	"github.com/google/uuid"
)

type publicCapabilityTestChain struct {
	ids          []uuid.UUID
	capabilities []repositories.RuntimeAssetCapability
}

func (c *publicCapabilityTestChain) Name() string                       { return "capability-test" }
func (c *publicCapabilityTestChain) Config() any                        { return c }
func (c *publicCapabilityTestChain) ApplyProcessMode(config.Mode) error { return nil }
func (c *publicCapabilityTestChain) BlockchainIDs() []uuid.UUID {
	return append([]uuid.UUID(nil), c.ids...)
}
func (c *publicCapabilityTestChain) Init(Deps) (bool, error) { return true, nil }
func (c *publicCapabilityTestChain) PublicAssetCapabilities() []repositories.RuntimeAssetCapability {
	return append([]repositories.RuntimeAssetCapability(nil), c.capabilities...)
}

func TestCollectPublicAssetCapabilitiesMasksDepositWithoutLocalWorker(t *testing.T) {
	networkID := uuid.New()
	chain := &publicCapabilityTestChain{
		ids: []uuid.UUID{networkID},
		capabilities: []repositories.RuntimeAssetCapability{{
			NetworkID: networkID, Standard: models.AssetStandardNative,
			DepositEnabled: true, WithdrawalEnabled: true,
		}},
	}

	withoutWorker, err := CollectPublicAssetCapabilities([]Chain{chain}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(withoutWorker) != 1 || withoutWorker[0].DepositEnabled ||
		!withoutWorker[0].WithdrawalEnabled || withoutWorker[0].SweepEnabled {
		t.Fatalf("capability without local deposit worker = %#v", withoutWorker)
	}
	if !chain.capabilities[0].DepositEnabled {
		t.Fatal("collector mutated provider-owned capability memory")
	}

	withWorker, err := CollectPublicAssetCapabilities([]Chain{chain}, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(withWorker) != 1 || !withWorker[0].DepositEnabled ||
		!withWorker[0].WithdrawalEnabled || withWorker[0].SweepEnabled {
		t.Fatalf("capability with local deposit worker = %#v", withWorker)
	}
}

func TestCollectPublicAssetCapabilitiesRejectsForeignAndDuplicateClaims(t *testing.T) {
	networkID := uuid.New()
	foreignID := uuid.New()
	foreign := &publicCapabilityTestChain{
		ids: []uuid.UUID{networkID},
		capabilities: []repositories.RuntimeAssetCapability{{
			NetworkID: foreignID, Standard: models.AssetStandardNative,
			DepositEnabled: true,
		}},
	}
	if _, err := CollectPublicAssetCapabilities([]Chain{foreign}, true); err == nil {
		t.Fatal("collector admitted a capability for a foreign network")
	}

	duplicate := repositories.RuntimeAssetCapability{
		NetworkID: networkID, Standard: models.AssetStandardNative,
		DepositEnabled: true,
	}
	first := &publicCapabilityTestChain{
		ids:          []uuid.UUID{networkID},
		capabilities: []repositories.RuntimeAssetCapability{duplicate},
	}
	second := &publicCapabilityTestChain{
		ids:          []uuid.UUID{networkID},
		capabilities: []repositories.RuntimeAssetCapability{duplicate},
	}
	if _, err := CollectPublicAssetCapabilities([]Chain{first, second}, true); err == nil {
		t.Fatal("collector admitted duplicate network/standard ownership")
	}
}

func TestEVMCapabilitiesFailClosedBeforeCanonicalProvision(t *testing.T) {
	chain := &evmChain{}
	if capabilities := chain.PublicAssetCapabilities(); len(capabilities) != 0 {
		t.Fatalf("unprovisioned EVM capabilities = %#v", capabilities)
	}
}

// TestCollectPublicAssetCapabilitiesReportsEachChainsOwnSweepLane.
//
// Sweep admission is process-local, and the chain itself is now the only thing
// that knows whether THIS replica composed a sweep worker. A second,
// process-wide flag used to override that answer with false for every chain at
// once, so a replica genuinely sweeping Bitcoin or Tron still advertised
// sweep: false — fail-closed, but a lie about a lane that was running.
func TestCollectPublicAssetCapabilitiesReportsEachChainsOwnSweepLane(t *testing.T) {
	sweeping, idle := uuid.New(), uuid.New()
	chain := &publicCapabilityTestChain{
		ids: []uuid.UUID{sweeping, idle},
		capabilities: []repositories.RuntimeAssetCapability{
			{
				NetworkID: sweeping, Standard: models.AssetStandardNative,
				DepositEnabled: true, WithdrawalEnabled: true, SweepEnabled: true,
			},
			{
				NetworkID: idle, Standard: models.AssetStandardEVMERC20,
				DepositEnabled: true, WithdrawalEnabled: true, SweepEnabled: false,
			},
		},
	}

	collected, err := CollectPublicAssetCapabilities([]Chain{chain}, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(collected) != 2 {
		t.Fatalf("collected %d capabilities, want 2", len(collected))
	}
	for _, capability := range collected {
		want := capability.NetworkID == sweeping
		if capability.SweepEnabled != want {
			t.Fatalf("network %s reports sweep %v, want %v",
				capability.NetworkID, capability.SweepEnabled, want)
		}
	}
}
