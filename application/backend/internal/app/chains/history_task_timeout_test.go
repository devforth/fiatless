package chains

import (
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	bitcoinruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin/runtime"
	tronruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/tron/runtime"
)

func TestEveryFamilyDerivesATaskTimeoutThatOutlastsAnAttempt(t *testing.T) {
	t.Parallel()
	defaults := historybackfill.DefaultConfig()
	floor := defaults.AttemptTimeout + defaults.ShutdownBudget

	t.Run("bitcoin", func(t *testing.T) {
		db := testutil.NewPostgresDB(t)
		seedBuiltinBindingNetworks(t, db)
		node := newBitcoinNodeServer(t, bitcoinruntime.SignetReference)
		chain := newBitcoinContainmentChain(t, db, config.ModeTestnet, node.URL, nil)
		if err := chain.Provision(t.Context()); err != nil {
			t.Fatalf("provision testnet Bitcoin: %v", err)
		}
		requireDerivedTaskTimeout(t, historyTaskTimeoutOf(t, chain), floor)
	})

	t.Run("solana", func(t *testing.T) {
		db := testutil.NewPostgresDB(t)
		seedBuiltinBindingNetworks(t, db)
		chain, err := provisionSolanaChain(t, db, solanaCompositionNode(t), nil)
		if err != nil {
			t.Fatalf("provision testnet Solana: %v", err)
		}
		requireDerivedTaskTimeout(t, historyTaskTimeoutOf(t, chain), floor)
	})

	t.Run("xrpl", func(t *testing.T) {
		db := testutil.NewPostgresDB(t)
		seedBuiltinBindingNetworks(t, db)
		chain := &xrplChain{}
		loadXRPLChain(t, chain, db, xrplSweepTestNode(t), nil, config.ModeTestnet)
		if err := chain.Provision(t.Context()); err != nil {
			t.Fatalf("provision testnet XRPL: %v", err)
		}
		requireDerivedTaskTimeout(t, historyTaskTimeoutOf(t, chain), floor)
	})

	t.Run("evm", func(t *testing.T) {
		db := testutil.NewPostgresDB(t)
		seedBuiltinBindingNetworks(t, db)
		chain, err := provisionEVMChain(t, db, evmCompositionNode(t), nil)
		if err != nil {
			t.Fatalf("provision testnet EVM: %v", err)
		}
		requireDerivedTaskTimeout(t, historyTaskTimeoutOf(t, chain), floor)
	})

	t.Run("tron", func(t *testing.T) {
		db := testutil.NewPostgresDB(t)
		seedBuiltinBindingNetworks(t, db)
		chain, err := provisionTronChain(
			t, db, startTronCompositionNode(t, tronruntime.NileReference), nil)
		if err != nil {
			t.Fatalf("provision testnet Tron: %v", err)
		}
		requireDerivedTaskTimeout(t, historyTaskTimeoutOf(t, chain), floor)
	})
}

func requireDerivedTaskTimeout(t *testing.T, timeout, floor time.Duration) {
	t.Helper()
	if timeout <= floor {
		t.Fatalf("derived history task timeout %s does not outlast an attempt plus its "+
			"shutdown budget (%s); the task deadline would kill every attempt before it "+
			"could record an outcome", timeout, floor)
	}
}

// Reads the composed task list: that is what the scheduler receives.
func historyTaskTimeoutOf(t *testing.T, chain TaskProvider) time.Duration {
	t.Helper()
	var found []string
	for _, task := range chain.Tasks() {
		found = append(found, task.Name)
		if strings.Contains(task.Name, "history") {
			return task.Timeout
		}
	}
	t.Fatalf("no history task was registered; the schedule is %v. Every deposit "+
		"wallet would stay at history_sync_status='pending', which every "+
		"consolidation query requires to be 'completed'", found)
	return 0
}
