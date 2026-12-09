package chains

import (
	"context"
	"errors"
	"testing"

	bitcoinruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin/runtime"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// The runtime tests the check itself; this proves the composition root reaches it.
func TestBitcoinProvisionRefusesANodeOnAnotherNetwork(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)

	node := newBitcoinNodeServer(t, bitcoinruntime.MainnetReference)
	chain := newBitcoinContainmentChain(t, db, config.ModeTestnet, node.URL, nil)

	err := chain.Provision(context.Background())
	if err == nil {
		t.Fatal("Bitcoin provisioned against a node serving another network's " +
			"genesis, so that node's blocks would be ingested under this " +
			"network's immutable identity")
	}
	if !errors.Is(err, bitcoinruntime.ErrNetworkMismatch) {
		t.Fatalf("provision returned %v, want ErrNetworkMismatch", err)
	}
	// Only the checkpoint: Bitcoin seeds its identity row before verifying, and that row is correct.
	requireNoProvisionResidue(t, db, "chain_sync_checkpoints")
}
