package chains

import (
	"context"
	"errors"
	"testing"

	bitcoinruntime "fiatless/internal/chainsync/bitcoin/runtime"
	"fiatless/internal/config"
	"fiatless/internal/testutil"
)

// TestBitcoinProvisionRefusesANodeOnAnotherNetwork proves the composition root
// reaches the runtime's genesis check (R0).
//
// The check is tested inside internal/chainsync/bitcoin/runtime. What nothing
// proved is that the CHAINS layer reaches it: a composition that provisioned
// before verifying, or that logged the refusal and continued, would leave that
// runtime test green while the deployment ingested another network's blocks.
//
// Bitcoin's CAIP-2 reference IS the truncated genesis hash, so the node proves
// its own identity in one call. The failure it prevents is a testnet deployment
// pointed at a mainnet node — or the reverse — after which signet or mainnet
// blocks are ingested under the other network's immutable identity and
// worthless coins are credited as BTC deposits with no error anywhere.
func TestBitcoinProvisionRefusesANodeOnAnotherNetwork(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)

	// Testnet deployments serve signet. This node answers with MAINNET's
	// genesis, which is what a copy-pasted node URL actually looks like.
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
	// No CHECKPOINT: ingestion never anchored, so no block from the wrong node
	// entered this network's history. The identity row is deliberately not
	// asserted — Bitcoin seeds before it verifies, and the row it writes names
	// its own configured network rather than the node's, so it is correct and a
	// later start against the right node reuses it.
	requireNoProvisionResidue(t, db, "chain_sync_checkpoints")
}
