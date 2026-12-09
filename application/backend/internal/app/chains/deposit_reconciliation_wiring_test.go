package chains

import (
	"context"
	"sync/atomic"
	"testing"

	bitcoinruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin/runtime"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/constants"
	"github.com/devforth/fiatless/application/backend/internal/depositrecon"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// What the running process reconciles, startup schedules: every family composes the deposit reconciliation through
// the real Provision, and its coverage check fails without it.
func TestEveryFamilyComposesTheDepositReconciliation(t *testing.T) {
	t.Parallel()
	t.Run("evm", func(t *testing.T) {
		db := testutil.NewPostgresDB(t)
		seedBuiltinBindingNetworks(t, db)
		chain, err := provisionEVMChain(t, db, evmCompositionNode(t), nil)
		if err != nil {
			t.Fatalf("provision Ethereum: %v", err)
		}
		requireCustodyReader(t, chain, depositrecon.TaskName(constants.GetEthereumBlockchainID(models.EthereumTestnetSepolia)))
	})
	t.Run("tron", func(t *testing.T) {
		db := testutil.NewPostgresDB(t)
		seedBuiltinBindingNetworks(t, db)
		_, address, solidity := startTronCustodyTestNode(t, 1_000_000, 0)
		chain, err := provisionTronChain(t, db, address, map[string]string{"TRON_SOLIDITY_NODE_ADDRESS": solidity})
		if err != nil {
			t.Fatalf("provision Tron: %v", err)
		}
		requireCustodyReader(t, chain, depositrecon.TaskName(constants.GetTronBlockchainID(models.TronTestnetNile)))
	})
	t.Run("bitcoin", func(t *testing.T) {
		db := testutil.NewPostgresDB(t)
		seedBuiltinBindingNetworks(t, db)
		node := newBitcoinNodeServer(t, bitcoinruntime.SignetReference)
		chain := newBitcoinContainmentChain(t, db, config.ModeTestnet, node.URL, nil)
		if err := chain.Provision(context.Background()); err != nil {
			t.Fatalf("provision Bitcoin: %v", err)
		}
		requireCustodyReader(t, chain, depositrecon.TaskName(chain.bundle.NetworkID()))
	})
	t.Run("solana", func(t *testing.T) {
		db := testutil.NewPostgresDB(t)
		seedBuiltinBindingNetworks(t, db)
		chain, err := provisionSolanaChain(t, db, solanaCompositionNode(t), nil)
		if err != nil {
			t.Fatalf("provision Solana: %v", err)
		}
		requireCustodyReader(t, chain, depositrecon.TaskName(constants.GetSolanaBlockchainID(models.SolanaDevnet)))
	})
	// Without a payout lane a read-only observer reads the treasury; either way the deposit wallets are read.
	for _, outbound := range []string{"true", "false"} {
		t.Run("xrpl outbound "+outbound, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			seedBuiltinBindingNetworks(t, db)
			var reads atomic.Int64
			chain := provisionedXRPLChain(t, db, xrplReserveTestNode(t, &reads),
				map[string]string{"XRPL_OUTBOUND_ENABLED": outbound})
			requireCustodyReader(t, chain, depositrecon.TaskName(constants.GetXRPLBlockchainID(models.XRPLTestnet)))
		})
	}
}
