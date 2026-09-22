package chains

import (
	"context"
	"strings"
	"testing"

	tronruntime "fiatless/internal/chainsync/tron/runtime"
	"fiatless/internal/config"
)

func TestADisabledTronRuntimeIsRefusedAndComposesNothing(t *testing.T) {
	chain := &tronChain{cfg: tronConfig{Mode: config.ModeTestnet}}
	err := chain.Provision(context.Background())
	if err == nil {
		t.Fatal("a Tron chain started with no ingestion path at all")
	}
	if !strings.Contains(err.Error(), "TRON_CANONICAL_ENABLED") {
		t.Fatalf("refused with %q, which does not name the setting to change", err)
	}
	if chain.bundle != nil {
		t.Fatal("a disabled Tron runtime composed a bundle")
	}
}

func TestTronCanonicalRuntimeRefusesWithoutANode(t *testing.T) {
	chain := &tronChain{cfg: tronConfig{
		Mode:      config.ModeTestnet,
		Canonical: tronruntime.Config{Enabled: true},
	}}
	err := chain.Provision(context.Background())
	if err == nil || !strings.Contains(err.Error(), "initialized node client") {
		t.Fatalf("enabled Tron runtime without a node = %v", err)
	}
	if chain.bundle != nil {
		t.Fatal("a failed provision left a bundle behind")
	}
}

func TestAnUnprovisionedTronBundleSchedulesNothing(t *testing.T) {
	canonical := &tronChain{
		cfg:    tronConfig{Mode: config.ModeTestnet},
		bundle: &tronruntime.Bundle{},
	}
	if scheduled := canonical.Tasks(); len(scheduled) != 0 {
		t.Fatalf("an unprovisioned Tron bundle scheduled %d task(s): %v",
			len(scheduled), taskNames(canonical))
	}
}

func TestTronCanonicalReferenceMatchesTheProcessMode(t *testing.T) {
	testnet := &tronChain{cfg: tronConfig{Mode: config.ModeTestnet}}
	if got := testnet.canonicalReference(); got != tronruntime.NileReference {
		t.Fatalf("testnet reference = %q, want %q", got, tronruntime.NileReference)
	}
	mainnet := &tronChain{cfg: tronConfig{Mode: config.ModeMainnet}}
	if got := mainnet.canonicalReference(); got != tronruntime.MainnetReference {
		t.Fatalf("mainnet reference = %q, want %q", got, tronruntime.MainnetReference)
	}
	if tronruntime.MainnetReference == tronruntime.NileReference {
		t.Fatal("mainnet and testnet share a CAIP-2 reference")
	}
}
