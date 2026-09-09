package chains

import (
	"strings"
	"testing"
	"time"

	"fiatless/internal/config"
	"fiatless/internal/historybackfill"
	"fiatless/internal/testutil"

	bitcoinruntime "fiatless/internal/chainsync/bitcoin/runtime"
	tronruntime "fiatless/internal/chainsync/tron/runtime"
)

// TestEveryFamilyDerivesATaskTimeoutThatOutlastsAnAttempt is the positive half:
// with the knob unset, each family registers a deadline strictly greater than
// an attempt plus the budget for recording its outcome.
func TestEveryFamilyDerivesATaskTimeoutThatOutlastsAnAttempt(t *testing.T) {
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
		requireDerivedTaskTimeout(t, chain.historyTask().Timeout, floor)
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

	// EVM and Tron were missing while this test was already called
	// "EveryFamily" — three of five. Every family but Bitcoin now exposes its
	// history loop through the runtime bundle rather than a chain field, which
	// is why they were easy to overlook: there is no historyTask() method to
	// notice the absence of. historyTaskTimeoutOf reads the published schedule,
	// so it works either way.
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

// historyTaskTimeoutOf reads the timeout from the COMPOSED task list rather than
// from a chain field.
//
// EVM and Tron build their history loop inside the runtime bundle with a private
// timeout, so there is no historyTask() to read — which is why both were missing
// from a test already named "EveryFamily". Going through Tasks() is also the
// better assertion: it is the value the scheduler actually receives, so a
// timeout correct on the chain struct but lost on the way to registration would
// still fail here.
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
