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

	withoutWorker, err := CollectPublicAssetCapabilities([]Chain{chain}, false, false)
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

	withWorker, err := CollectPublicAssetCapabilities([]Chain{chain}, true, false)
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
	if _, err := CollectPublicAssetCapabilities([]Chain{foreign}, true, false); err == nil {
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
	if _, err := CollectPublicAssetCapabilities([]Chain{first, second}, true, false); err == nil {
		t.Fatal("collector admitted duplicate network/standard ownership")
	}
}

func TestEVMCapabilitiesFailClosedBeforeCanonicalProvision(t *testing.T) {
	chain := &evmChain{}
	if capabilities := chain.PublicAssetCapabilities(); len(capabilities) != 0 {
		t.Fatalf("unprovisioned EVM capabilities = %#v", capabilities)
	}
}

// TestCollectPublicAssetCapabilitiesMasksSweepWithoutLocalWorker mirrors the
// deposit gate for sweeping.
//
// Sweep admission is process-local for the same reason deposit admission is: an
// API-only replica that advertises `sweep: true` is promising something no task
// on that host can perform. The gate existed for deposits and not for sweeps
// only because sweeping was never enabled — harmless by luck, not by design.
func TestCollectPublicAssetCapabilitiesMasksSweepWithoutLocalWorker(t *testing.T) {
	networkID := uuid.New()
	chain := &publicCapabilityTestChain{
		ids: []uuid.UUID{networkID},
		capabilities: []repositories.RuntimeAssetCapability{{
			NetworkID: networkID, Standard: models.AssetStandardNative,
			DepositEnabled: true, WithdrawalEnabled: true, SweepEnabled: true,
		}},
	}

	withoutWorker, err := CollectPublicAssetCapabilities([]Chain{chain}, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(withoutWorker) != 1 || withoutWorker[0].SweepEnabled {
		t.Fatalf("capability without a local sweep worker = %#v", withoutWorker)
	}
	if !chain.capabilities[0].SweepEnabled {
		t.Fatal("collector mutated provider-owned capability memory")
	}

	withWorker, err := CollectPublicAssetCapabilities([]Chain{chain}, true, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(withWorker) != 1 || !withWorker[0].SweepEnabled {
		t.Fatalf("capability with a local sweep worker = %#v", withWorker)
	}
}
