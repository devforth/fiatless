package app

import (
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/constants"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// One start runs Bitcoin Signet; then its node lost the chain and the network halted as the scanner halts it, keeping
// the node's head far under its anchor. boot starts again over that database.
func StartedOnceThenHaltedByANodeReset(t *testing.T) (boot func() *App) {
	t.Helper()
	admin := composeEnvironment(t, bitcoinGenesisNode(t, signetGenesis))
	first := composeApp(t)
	if len(first.ChainFailures) != 0 || len(first.Chains) != 1 {
		t.Fatalf("the first start composed %d chains and left out %v", len(first.Chains), first.ChainFailures)
	}
	for _, chain := range first.Chains {
		closeChain(chain)
	}
	network := constants.GetBitcoinBlockchainID(models.BitcoinSignet)
	testutil.MustExec(t, admin, `
		UPDATE chain_sync_checkpoints
		   SET observed_position = 1, observed_hash = repeat('d', 64), safe_position = NULL, safe_hash = NULL,
		       finalized_position = NULL, finalized_hash = NULL, node_heads_observed_at = now(), scanner_stale = true,
		       scanner_lag = NULL, halted_at = now(), halt_reason = ?, last_error = ?
		 WHERE blockchain_id = ? AND next_position > 2`,
		scan.NodeHeadBelowCheckpoint, scan.NodeHeadBelowCheckpoint, network)
	if countWhere(t, admin, "chain_sync_checkpoints", network) != 1 {
		t.Fatal("the first start left Bitcoin Signet no scanner checkpoint")
	}
	return func() *App { return composeApp(t) }
}
