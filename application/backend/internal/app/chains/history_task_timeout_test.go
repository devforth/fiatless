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

// R1's ordering rule, at each family's own composition rather than only in the
// helper that states it.
//
// The task Timeout cancels the context an attempt runs on. Until this was
// enforced, four families shipped a 120s task deadline against the 10m default
// attempt timeout: the task deadline always won and killed the attempt in the
// one state that recorded nothing, so the row kept its attempt_count, the lease
// expired, and the next replica repeated the same 120s forever. Nothing logged,
// and the wallet stayed at history_sync_status='pending' — which every
// consolidation query requires to be 'completed', so the chain silently swept
// nothing.
//
// EVM's own refusal lives in its runtime package and is covered there; these are
// the three families composed by this module. Tron's is covered beside its
// bundle, for the same reason: that is where its history lane is composed.
const violatingTaskTimeout = "120s"

func TestBitcoinRefusesATaskTimeoutShorterThanAnAttempt(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	node := newBitcoinNodeServer(t, bitcoinruntime.SignetReference)
	chain := newBitcoinContainmentChain(t, db, config.ModeTestnet, node.URL, map[string]string{
		"BITCOIN_HISTORY_TASK_TIMEOUT": violatingTaskTimeout,
	})

	err := chain.Provision(t.Context())
	requireTaskTimeoutRefusal(t, err)
	if chain.historyTask() != nil {
		t.Fatal("the refused configuration still registered a history task")
	}
}

func TestSolanaRefusesATaskTimeoutShorterThanAnAttempt(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	chain, err := provisionSolanaChain(t, db, solanaCompositionNode(t), map[string]string{
		"SOLANA_HISTORY_TASK_TIMEOUT": violatingTaskTimeout,
	})
	requireTaskTimeoutRefusal(t, err)
	if chain.historyTask() != nil {
		t.Fatal("the refused configuration still registered a history task")
	}
}

func TestXRPLRefusesATaskTimeoutShorterThanAnAttempt(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	chain := &xrplChain{}
	loadXRPLChain(t, chain, db, xrplSweepTestNode(t), map[string]string{
		"XRPL_HISTORY_TASK_TIMEOUT": violatingTaskTimeout,
	}, config.ModeTestnet)

	err := chain.Provision(t.Context())
	requireTaskTimeoutRefusal(t, err)
	if chain.historyTask() != nil {
		t.Fatal("the refused configuration still registered a history task")
	}
}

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
		requireDerivedTaskTimeout(t, chain.historyTask().Timeout, floor)
	})

	t.Run("xrpl", func(t *testing.T) {
		db := testutil.NewPostgresDB(t)
		seedBuiltinBindingNetworks(t, db)
		chain := &xrplChain{}
		loadXRPLChain(t, chain, db, xrplSweepTestNode(t), nil, config.ModeTestnet)
		if err := chain.Provision(t.Context()); err != nil {
			t.Fatalf("provision testnet XRPL: %v", err)
		}
		requireDerivedTaskTimeout(t, chain.historyTask().Timeout, floor)
	})

	// EVM and Tron were missing while this test was already called
	// "EveryFamily" — three of five. Both expose their history loop through the
	// runtime bundle rather than a chain field, which is why they were easy to
	// overlook: there is no historyTask() method to notice the absence of.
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

func requireTaskTimeoutRefusal(t *testing.T, err error) {
	t.Helper()
	// Which refusal, not merely that one happened: a fixture that fails because
	// its node is unreachable passes a bare "err != nil" while proving nothing.
	if err == nil || !strings.Contains(err.Error(), "history task timeout must exceed") {
		t.Fatalf("provisioning with a %s history task timeout = %v, want the ordering refusal",
			violatingTaskTimeout, err)
	}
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
