package chains

import (
	"context"
	"strings"
	"testing"

	tronruntime "fiatless/internal/chainsync/tron/runtime"
	"fiatless/internal/config"
)

// TestADisabledTronRuntimeIsRefusedAndComposesNothing proves a disabled lane
// never half-starts: it composes no bundle, and because canonical ingestion is
// the only Tron ingestion path there is, the chain is refused rather than left
// running with nothing recording deposits.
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

// TestTronCanonicalRuntimeRefusesWithoutANode proves the enabled path fails
// closed rather than starting without the node it reads every block from.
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

// TestAnUnprovisionedTronBundleSchedulesNothing is the fail-closed shape.
//
// This used to also assert that the legacy block parser and the Tronscan wallet
// sync were not scheduled beside the canonical lane, which was the money-safety
// half while two writers for one network existed. Those tasks are deleted, so
// nothing can produce their names and the check could no longer fail. What
// remains is the half that still can: a bundle that exists but has not
// provisioned must schedule NOTHING, never a partial set — a partial schedule
// starts, reports healthy, and quietly omits the loops that record deposits.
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

// TestTronCanonicalReferenceMatchesTheProcessMode proves the CAIP-2 reference
// written to the immutable runtime-identity row follows MODE. A wrong value
// there cannot be corrected in place.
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
