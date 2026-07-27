package chains

import (
	"context"
	"strings"
	"testing"

	tronruntime "fiatless/internal/chainsync/tron/runtime"
	"fiatless/internal/config"
)

// TestTronCanonicalRuntimeIsOffByDefault proves an unconfigured deployment
// provisions nothing: the canonical lane never starts by accident.
func TestTronCanonicalRuntimeIsOffByDefault(t *testing.T) {
	chain := &tronChain{cfg: tronConfig{Mode: config.ModeTestnet}}
	if err := chain.Provision(context.Background()); err != nil {
		t.Fatalf("provisioning a disabled Tron runtime: %v", err)
	}
	if chain.bundle != nil {
		t.Fatal("a disabled Tron runtime composed a bundle")
	}
}

// TestTronCanonicalRuntimeRefusesWithoutANode proves the enabled path fails
// closed rather than silently continuing on the legacy parser.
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

// TestTronCanonicalRuntimeReplacesTheLegacyParser is the money-safety property
// of this wiring. The legacy block parser and the canonical lane both write
// deposits for the same network on different models; scheduling them together
// would count every deposit twice. Canonical mode must therefore replace the
// legacy tasks, never join them.
func TestTronCanonicalRuntimeReplacesTheLegacyParser(t *testing.T) {
	canonical := &tronChain{
		cfg: tronConfig{Mode: config.ModeTestnet},
		// A bundle that exists but has not provisioned contributes no tasks,
		// which is exactly the fail-closed shape: no canonical tasks and no
		// legacy ones either.
		bundle: &tronruntime.Bundle{},
	}
	for _, task := range canonical.Tasks() {
		if strings.Contains(task.Name, "tron-blocks") ||
			strings.Contains(task.Name, "wallet-sync") {
			t.Fatalf("canonical Tron scheduled the legacy task %q", task.Name)
		}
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
