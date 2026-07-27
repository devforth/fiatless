package chains

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/bitcoinoutbound"
	bitcoinruntime "fiatless/internal/chainsync/bitcoin/runtime"
	solanaruntime "fiatless/internal/chainsync/solana/runtime"
	xrplruntime "fiatless/internal/chainsync/xrpl/runtime"
	"fiatless/internal/config"
	"fiatless/internal/walletallocation"
)

// TestCanonicalRuntimesAreOffByDefault proves an unconfigured deployment
// provisions nothing on any of the three newly wired chains. A canonical lane
// that started by accident would write a second model of every deposit.
func TestCanonicalRuntimesAreOffByDefault(t *testing.T) {
	bitcoin := &bitcoinChain{cfg: bitcoinConfig{Mode: config.ModeTestnet}}
	solana := &solanaChain{cfg: solanaConfig{Mode: config.ModeTestnet}}
	xrpl := &xrplChain{cfg: xrplConfig{Mode: config.ModeTestnet}}

	for name, provision := range map[string]func() error{
		"bitcoin": func() error { return bitcoin.Provision(context.Background()) },
		"solana":  func() error { return solana.Provision(context.Background()) },
		"xrpl":    func() error { return xrpl.Provision(context.Background()) },
	} {
		if err := provision(); err != nil {
			t.Fatalf("provisioning a disabled %s runtime: %v", name, err)
		}
	}
	if bitcoin.bundle != nil || solana.bundle != nil || xrpl.bundle != nil {
		t.Fatal("a disabled runtime composed a bundle")
	}
	// And an unprovisioned Bitcoin chain contributes no UTXO ingestion either:
	// that lane reads rows the canonical runtime writes, so running it alone
	// would poll a set nothing fills.
	if len(bitcoin.Tasks()) != 0 || len(xrpl.Tasks()) != 0 {
		t.Fatal("a disabled runtime contributed tasks")
	}
}

// TestSolanaCanonicalReplacesTheLegacyTask is the money-safety property of this
// wiring, and the only one of the three chains where it can be violated.
//
// The legacy transactions task and the canonical lane both write deposits for
// the same network on different models. Scheduling them together counts every
// deposit twice. Canonical mode must therefore REPLACE the legacy task — and a
// bundle that exists but has not provisioned must resurrect neither, because the
// operator asked for canonical ingestion.
func TestSolanaCanonicalReplacesTheLegacyTask(t *testing.T) {
	legacy := &solanaChain{cfg: solanaConfig{Mode: config.ModeTestnet}}
	if len(legacy.Tasks()) == 0 {
		t.Fatal("without a canonical bundle Solana must still run its legacy task")
	}

	canonical := &solanaChain{
		cfg:    solanaConfig{Mode: config.ModeTestnet},
		bundle: &solanaruntime.Bundle{},
	}
	for _, task := range canonical.Tasks() {
		if strings.Contains(strings.ToLower(task.Name), "solana-transactions") {
			t.Fatalf("canonical Solana scheduled the legacy task %q", task.Name)
		}
	}
}

// TestBitcoinUTXOIngestionIsBoundToTheCanonicalRuntime.
//
// The reservation lane selects from a set only this ingester fills. If the
// ingester ran without the canonical runtime it would poll a set nothing writes;
// if the runtime ran without the ingester, every Bitcoin withdrawal would report
// insufficient funds — and both failures look exactly like an empty wallet.
func TestBitcoinUTXOIngestionIsBoundToTheCanonicalRuntime(t *testing.T) {
	chain := &bitcoinChain{cfg: bitcoinConfig{Mode: config.ModeTestnet}}
	if chain.ingester != nil {
		t.Fatal("a disabled Bitcoin runtime composed a UTXO ingester")
	}
	for _, task := range chain.Tasks() {
		if strings.Contains(task.Name, "utxo-ingest") {
			t.Fatalf("UTXO ingestion scheduled without a canonical runtime: %q", task.Name)
		}
	}
}

// TestXRPLCanonicalRefusesWithoutANode proves the enabled path fails closed. XRPL
// has no legacy ingestion, so a silent failure here would simply mean no deposits
// were ever recorded, with nothing to notice.
func TestXRPLCanonicalRefusesWithoutANode(t *testing.T) {
	chain := &xrplChain{cfg: xrplConfig{
		Mode:      config.ModeTestnet,
		Canonical: xrplruntime.Config{Enabled: true},
	}}
	err := chain.Provision(context.Background())
	if err == nil || !strings.Contains(err.Error(), "XRPL_NODE_URL") {
		t.Fatalf("enabled XRPL runtime without a node = %v", err)
	}
	if chain.bundle != nil {
		t.Fatal("a failed provision left a bundle behind")
	}
}

// TestCanonicalReferencesFollowTheProcessMode.
//
// The reference is written into the IMMUTABLE chain_runtime_identities row and
// cannot be corrected in place afterwards. Each runtime now also verifies it
// against the node before provisioning, so a wrong value here is caught — but
// only if mainnet and testnet actually differ, which is what this asserts.
func TestCanonicalReferencesFollowTheProcessMode(t *testing.T) {
	for name, testCase := range map[string]struct {
		testnet, mainnet      func() string
		wantTestnet, wantMain string
	}{
		"bitcoin": {
			testnet:     (&bitcoinChain{cfg: bitcoinConfig{Mode: config.ModeTestnet}}).canonicalReference,
			mainnet:     (&bitcoinChain{cfg: bitcoinConfig{Mode: config.ModeMainnet}}).canonicalReference,
			wantTestnet: bitcoinruntime.SignetReference, wantMain: bitcoinruntime.MainnetReference,
		},
		"solana": {
			testnet:     (&solanaChain{cfg: solanaConfig{Mode: config.ModeTestnet}}).canonicalReference,
			mainnet:     (&solanaChain{cfg: solanaConfig{Mode: config.ModeMainnet}}).canonicalReference,
			wantTestnet: solanaruntime.DevnetReference, wantMain: solanaruntime.MainnetReference,
		},
		"xrpl": {
			testnet:     (&xrplChain{cfg: xrplConfig{Mode: config.ModeTestnet}}).canonicalReference,
			mainnet:     (&xrplChain{cfg: xrplConfig{Mode: config.ModeMainnet}}).canonicalReference,
			wantTestnet: xrplruntime.TestnetReference, wantMain: xrplruntime.MainnetReference,
		},
	} {
		t.Run(name, func(t *testing.T) {
			if got := testCase.testnet(); got != testCase.wantTestnet {
				t.Fatalf("testnet reference = %q, want %q", got, testCase.wantTestnet)
			}
			if got := testCase.mainnet(); got != testCase.wantMain {
				t.Fatalf("mainnet reference = %q, want %q", got, testCase.wantMain)
			}
			if testCase.wantTestnet == testCase.wantMain {
				t.Fatal("mainnet and testnet share a CAIP-2 reference")
			}
		})
	}
}

// TestMainnetBitcoinRefusesWithdrawalsWithoutASweep.
//
// This is the one mainnet gate that is not about a lane being absent — it is
// about two lanes being individually enabled and jointly useless. Bitcoin
// withdrawals spend the TREASURY and nothing else, deposits land on per-wallet
// addresses, and only the consolidation sweep connects them. Enable withdrawals
// without it on mainnet and every payout fails as insufficient funds while the
// money sits in the deployment's own deposit addresses — a report identical to
// an empty wallet.
func TestMainnetBitcoinRefusesWithdrawalsWithoutASweep(t *testing.T) {
	networkID := uuid.New()
	chain := &bitcoinChain{cfg: bitcoinConfig{
		Mode:     config.ModeMainnet,
		Outbound: bitcoinoutbound.TaskConfig{Enabled: true},
	}}
	_, _, err := chain.buildSweepWorker(networkID, nil)
	if err == nil {
		t.Fatal("mainnet Bitcoin accepted withdrawals with no consolidation lane")
	}
	if !strings.Contains(err.Error(), "BITCOIN_SWEEP_ENABLED") {
		t.Fatalf("refused with %q, which does not name the setting to change", err)
	}

	// Testnet is free to run without one: nothing there is customer money, and
	// forcing the lane on would make every test deployment need a funded
	// treasury.
	testnet := &bitcoinChain{cfg: bitcoinConfig{
		Mode:     config.ModeTestnet,
		Outbound: bitcoinoutbound.TaskConfig{Enabled: true},
	}}
	if _, _, err := testnet.buildSweepWorker(networkID, nil); err != nil {
		t.Fatalf("testnet Bitcoin was forced to sweep: %v", err)
	}

	// And a mainnet deposit-only deployment is fine. It never spends, so leaving
	// coins where they landed is a cost decision that belongs to the operator
	// rather than a fault. Without this arm the gate would be "mainnet must
	// sweep", which is a different and wrong rule.
	depositOnly := &bitcoinChain{cfg: bitcoinConfig{Mode: config.ModeMainnet}}
	if _, _, err := depositOnly.buildSweepWorker(networkID, nil); err != nil {
		t.Fatalf("a mainnet deposit-only deployment was refused: %v", err)
	}
}

// TestMainnetRefusesAChainWithoutCanonicalIngestion.
//
// Every money-safety property v1 claims belongs to the canonical lane. Without
// it a mainnet chain either falls back to legacy ingestion — a different model
// of a deposit, uncovered by the spend gates, reorg reversal and settlement
// proofs — or, on Bitcoin and XRPL, schedules nothing at all and records no
// deposits while looking perfectly healthy. The second is why this is a startup
// refusal: a silently idle chain is indistinguishable from a quiet one.
func TestMainnetRefusesAChainWithoutCanonicalIngestion(t *testing.T) {
	for name, provision := range map[string]func(config.Mode) error{
		"bitcoin": func(mode config.Mode) error {
			return (&bitcoinChain{cfg: bitcoinConfig{Mode: mode}}).Provision(context.Background())
		},
		"solana": func(mode config.Mode) error {
			return (&solanaChain{cfg: solanaConfig{Mode: mode}}).Provision(context.Background())
		},
		"xrpl": func(mode config.Mode) error {
			return (&xrplChain{cfg: xrplConfig{Mode: mode}}).Provision(context.Background())
		},
		"tron": func(mode config.Mode) error {
			return (&tronChain{cfg: tronConfig{Mode: mode}}).Provision(context.Background())
		},
	} {
		err := provision(config.ModeMainnet)
		if err == nil {
			t.Fatalf("mainnet %s started with canonical ingestion disabled", name)
		}
		if !strings.Contains(err.Error(), "CANONICAL_ENABLED") {
			t.Fatalf("%s refused with %q, which does not name the setting to change",
				name, err)
		}

		// Testnet stays exempt: the legacy path is how existing deployments run,
		// and forcing canonical everywhere would make every development
		// environment need a full node.
		if err := provision(config.ModeTestnet); err != nil {
			t.Fatalf("testnet %s was forced onto the canonical runtime: %v", name, err)
		}
	}
}

// stubActivationHook satisfies walletallocation.ActivationHook with no
// behaviour, which is all the history gate inspects — presence, not conduct.
type stubActivationHook struct{}

func (stubActivationHook) WalletActivated(
	context.Context, *gorm.DB, walletallocation.Job, walletallocation.Allocation, time.Time,
) error {
	return nil
}

// TestTronSweepHistoryGate covers both directions of the gate that decides
// whether Tron consolidation may compose.
//
// The positive direction is the one that was missing. The first version of this
// gate read c.bundle, which Provision assigns only AFTER the sweep worker is
// built — nil on every fresh provision — so TRON_SWEEP_ENABLED=true refused
// startup even with Tronscan fully configured. Fail-closed, invisible to every
// existing test, and exactly the "lane that can never start" class this
// codebase keeps refusing at startup elsewhere. The gate now takes the hook as
// a value, which makes the ordering mistake unrepresentable, and this test is
// the proof the gate can actually open.
func TestTronSweepHistoryGate(t *testing.T) {
	if err := tronSweepHistoryGate(nil); err == nil {
		t.Fatal("a missing history lane was accepted; the sweep would run and consolidate nothing")
	} else if !strings.Contains(err.Error(), "TRONSCAN_BASE_URL") {
		t.Fatalf("refused with %q, which does not name the setting to change", err)
	}
	if err := tronSweepHistoryGate(stubActivationHook{}); err != nil {
		t.Fatalf("a composed history lane was refused: %v", err)
	}
}
