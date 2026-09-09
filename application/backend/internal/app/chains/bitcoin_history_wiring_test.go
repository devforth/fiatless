package chains

import (
	"context"
	"strings"
	"testing"

	bitcoinruntime "fiatless/internal/chainsync/bitcoin/runtime"
	"fiatless/internal/config"
	"fiatless/internal/testutil"
)

// TestBitcoinProvisionComposesTheHistoryLane is the reachability half of U2 for
// Bitcoin, and it goes through the real Provision rather than assigning a worker
// into the struct — an injected pointer proves the type compiles, not that
// startup ever builds one.
//
// Every way this can be wrong is silent. If ActivationHook returns nil, no
// wallet allocation ever enqueues a history job: deposit_wallets.
// history_sync_status stays 'pending' for the life of the deployment, every
// consolidation query skips those wallets, and on Bitcoin an unswept deposit is
// an unpayable one — withdrawals spend the treasury and nothing else. If the
// task is missing, jobs are enqueued and nothing drains them, which looks
// identical. Neither logs anything.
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
	// The schedule must also account for itself: a task that exists but is not
	// claimed by the chain's own coverage check is one nothing is watching.
	if err := chain.ValidateTasks(chain.Tasks()); err != nil {
		t.Fatalf("the composed schedule failed its own coverage check: %v", err)
	}
}

// TestBitcoinWithoutACanonicalRuntimeIsRefusedAndHasNoHistoryLane is the
// negative half. The boundary a history job freezes IS the canonical scanner's
// checkpoint, so a deployment with no canonical runtime must enqueue nothing
// rather than enqueue jobs against a checkpoint that does not exist — and,
// since canonical is now the only ingestion path, must not start either.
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
