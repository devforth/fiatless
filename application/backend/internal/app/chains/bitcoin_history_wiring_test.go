package chains

import (
	"context"
	"strings"
	"testing"

	bitcoinruntime "fiatless/internal/chainsync/bitcoin/runtime"
	"fiatless/internal/config"
	"fiatless/internal/testutil"
)

// Through the real Provision: an injected worker proves the type compiles, not that startup builds one.
func TestBitcoinProvisionComposesTheHistoryLane(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	node := newBitcoinNodeServer(t, bitcoinruntime.SignetReference)
	chain := newBitcoinContainmentChain(t, db, config.ModeTestnet, node.URL, nil)

	if err := chain.Provision(context.Background()); err != nil {
		t.Fatalf("testnet Bitcoin failed to provision: %v", err)
	}
	if chain.bundle.HistoryTask() == nil || chain.bundle.ActivationHook() == nil {
		t.Fatal("Provision composed no history lane; every deposit wallet would stay " +
			"at history_sync_status='pending' and never be consolidated")
	}
	if chain.ActivationHook() == nil {
		t.Fatal("the chain contributes no activation hook, so wallet allocation " +
			"enqueues no history job and the boundary H is never frozen")
	}
	requireTask(t, taskNames(chain), "canonical-bitcoin-history-")
	if err := chain.ValidateTasks(chain.Tasks()); err != nil {
		t.Fatalf("the composed schedule failed its own coverage check: %v", err)
	}
}

func TestBitcoinWithoutACanonicalRuntimeIsRefusedAndHasNoHistoryLane(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	node := newBitcoinNodeServer(t, bitcoinruntime.SignetReference)
	chain := newBitcoinContainmentChain(t, db, config.ModeTestnet, node.URL, map[string]string{
		"BITCOIN_CANONICAL_ENABLED": "false",
	})

	err := chain.Provision(context.Background())
	if err == nil {
		t.Fatal("a testnet Bitcoin chain started with no ingestion path at all")
	}
	if !strings.Contains(err.Error(), "BITCOIN_CANONICAL_ENABLED") {
		t.Fatalf("refused with %q, which does not name the setting to change", err)
	}
	if chain.bundle != nil || chain.ActivationHook() != nil {
		t.Fatal("a chain with no canonical runtime composed a history lane; its jobs " +
			"would freeze a boundary no scanner owns")
	}
	requireNoTask(t, taskNames(chain), "canonical-bitcoin-history-")
}
