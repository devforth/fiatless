package chains

import (
	"context"
	"testing"

	bitcoinruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin/runtime"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// Through the real Provision: an injected worker proves the type compiles, not that startup builds one.
func TestBitcoinProvisionComposesTheHistoryLane(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	node := newBitcoinNodeServer(t, bitcoinruntime.SignetReference)
	chain := newBitcoinContainmentChain(t, db, config.ModeTestnet, node.URL, nil)

	if err := chain.Provision(context.Background()); err != nil {
		t.Fatalf("testnet Bitcoin failed to provision: %v", err)
	}
	if chain.bundle.HistoryTask() == nil || !chain.bundle.HasHistory() {
		t.Fatal("Provision composed no history lane; every deposit wallet would stay " +
			"at history_sync_status='pending' and never be consolidated")
	}
	requireTask(t, taskNames(chain), "canonical-bitcoin-history-")
	if err := chain.ValidateTasks(chain.Tasks()); err != nil {
		t.Fatalf("the composed schedule failed its own coverage check: %v", err)
	}
}
