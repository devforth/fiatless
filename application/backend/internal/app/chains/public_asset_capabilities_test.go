package chains

import (
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"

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

// Deposits need no worker of this process now: a chain's deposit capability is published as it states it.
func TestCollectPublicAssetCapabilitiesPublishesTheChainsDeposit(t *testing.T) {
	t.Parallel()
	networkID := uuid.New()
	chain := &publicCapabilityTestChain{
		ids: []uuid.UUID{networkID},
		capabilities: []repositories.RuntimeAssetCapability{{
			NetworkID: networkID, Standard: models.AssetStandardNative,
			DepositEnabled: true, WithdrawalEnabled: true,
		}},
	}
	collected, err := CollectPublicAssetCapabilities([]Chain{chain})
	if err != nil {
		t.Fatal(err)
	}
	if len(collected) != 1 || !collected[0].DepositEnabled ||
		!collected[0].WithdrawalEnabled || collected[0].SweepEnabled {
		t.Fatalf("collected capability = %#v", collected)
	}
}

func TestCollectPublicAssetCapabilitiesRejectsForeignAndDuplicateClaims(t *testing.T) {
	t.Parallel()
	networkID := uuid.New()
	foreignID := uuid.New()
	foreign := &publicCapabilityTestChain{
		ids: []uuid.UUID{networkID},
		capabilities: []repositories.RuntimeAssetCapability{{
			NetworkID: foreignID, Standard: models.AssetStandardNative,
			DepositEnabled: true,
		}},
	}
	if _, err := CollectPublicAssetCapabilities([]Chain{foreign}); err == nil {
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
	if _, err := CollectPublicAssetCapabilities([]Chain{first, second}); err == nil {
		t.Fatal("collector admitted duplicate network/standard ownership")
	}
}

func TestEVMCapabilitiesFailClosedBeforeCanonicalProvision(t *testing.T) {
	t.Parallel()
	chain := &evmChain{}
	if capabilities := chain.PublicAssetCapabilities(); len(capabilities) != 0 {
		t.Fatalf("unprovisioned EVM capabilities = %#v", capabilities)
	}
}

func TestCollectPublicAssetCapabilitiesReportsEachChainsOwnSweepLane(t *testing.T) {
	t.Parallel()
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

	collected, err := CollectPublicAssetCapabilities([]Chain{chain})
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
