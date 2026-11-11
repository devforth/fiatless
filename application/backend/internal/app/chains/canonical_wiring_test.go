package chains

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/sethvargo/go-envconfig"
	"gorm.io/gorm"

	"fiatless/internal/bitcoinoutbound"
	bitcoinruntime "fiatless/internal/chainsync/bitcoin/runtime"
	solanaruntime "fiatless/internal/chainsync/solana/runtime"
	xrplruntime "fiatless/internal/chainsync/xrpl/runtime"
	"fiatless/internal/config"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"
	"fiatless/internal/walletallocation"
)

func TestADisabledCanonicalRuntimeComposesNothing(t *testing.T) {
	bitcoin := &bitcoinChain{cfg: bitcoinConfig{Mode: config.ModeTestnet}}
	solana := &solanaChain{cfg: solanaConfig{Mode: config.ModeTestnet}}
	xrpl := &xrplChain{cfg: xrplConfig{Mode: config.ModeTestnet}}

	for name, provision := range map[string]func() error{
		"bitcoin": func() error { return bitcoin.Provision(context.Background()) },
		"solana":  func() error { return solana.Provision(context.Background()) },
		"xrpl":    func() error { return xrpl.Provision(context.Background()) },
	} {
		err := provision()
		if err == nil {
			t.Fatalf("a %s chain started with no ingestion path at all", name)
		}
		if !strings.Contains(err.Error(), "CANONICAL_ENABLED") {
			t.Fatalf("%s refused with %q, which does not name the setting to change",
				name, err)
		}
	}
	if bitcoin.bundle != nil || solana.bundle != nil || xrpl.bundle != nil {
		t.Fatal("a disabled runtime composed a bundle")
	}
	if len(bitcoin.Tasks()) != 0 || len(xrpl.Tasks()) != 0 {
		t.Fatal("a disabled runtime contributed tasks")
	}
}

func TestAnUnprovisionedSolanaBundleSchedulesNothing(t *testing.T) {
	canonical := &solanaChain{
		cfg:    solanaConfig{Mode: config.ModeTestnet},
		bundle: &solanaruntime.Bundle{},
	}
	if scheduled := canonical.Tasks(); len(scheduled) != 0 {
		t.Fatalf("an unprovisioned Solana bundle scheduled %d task(s): %v",
			len(scheduled), taskNames(canonical))
	}
}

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

// net/http quotes a value that is no URL in its error, and /readyz shows a composition refusal unauthenticated: a key
// pasted into a node setting is refused by the setting's name before any client sees it.
func TestANodeURLThatIsNoURLIsRefusedByItsNameAlone(t *testing.T) {
	const pasted = "ZZ25PASTEDKEY0123456789abcdefXYZ"
	networks := func(t *testing.T) *gorm.DB {
		db := testutil.NewPostgresDB(t)
		seedBuiltinBindingNetworks(t, db)
		return db
	}
	bitcoin := func(t *testing.T, settings map[string]string) error {
		chain := configureBitcoinChain(t, settings["BITCOIN_NODE_URL"], settings)
		if err := initBitcoinChain(chain, networks(t), config.ModeTestnet); err != nil {
			return err
		}
		return chain.Provision(context.Background())
	}
	for setting, refuse := range map[string]func(t *testing.T) error{
		"BITCOIN_NODE_URL": func(t *testing.T) error { return bitcoin(t, map[string]string{"BITCOIN_NODE_URL": pasted}) },
		"BITCOIN_HISTORY_INDEX_URL": func(t *testing.T) error {
			return bitcoin(t, map[string]string{"BITCOIN_NODE_URL": "http://127.0.0.1:1", "BITCOIN_HISTORY_INDEX_URL": pasted})
		},
		"SOLANA_NODE_URL": func(t *testing.T) error {
			_, err := provisionSolanaChain(t, networks(t), pasted, nil)
			return err
		},
		"XRPL_NODE_URL": func(t *testing.T) error {
			chain := &xrplChain{}
			if err := envconfig.ProcessWith(context.Background(), &envconfig.Config{
				Target: chain.Config(), Lookuper: envconfig.MapLookuper(map[string]string{
					"XRPL_WALLET_MNEMONIC": xrplSweepProvisionMnemonic, "XRPL_NODE_URL": pasted,
				}),
			}); err != nil {
				t.Fatal(err)
			}
			db := networks(t)
			_, err := chain.Init(Deps{Context: context.Background(), Mode: config.ModeTestnet, DB: db,
				Repos: repositories.NewRepositories(db)})
			return err
		},
	} {
		t.Run(setting, func(t *testing.T) {
			err := refuse(t)
			if err == nil || !strings.Contains(err.Error(), setting+" is not an http:// or https:// URL") ||
				!strings.Contains(err.Error(), "recreate the api") || strings.Contains(err.Error(), "ZZ25") {
				t.Fatalf("%s=%s composed as %v, want a refusal naming the setting alone", setting, pasted, err)
			}
		})
	}
}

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

	testnet := &bitcoinChain{cfg: bitcoinConfig{
		Mode:     config.ModeTestnet,
		Outbound: bitcoinoutbound.TaskConfig{Enabled: true},
	}}
	if _, _, err := testnet.buildSweepWorker(networkID, nil); err != nil {
		t.Fatalf("testnet Bitcoin was forced to sweep: %v", err)
	}

	depositOnly := &bitcoinChain{cfg: bitcoinConfig{Mode: config.ModeMainnet}}
	if _, _, err := depositOnly.buildSweepWorker(networkID, nil); err != nil {
		t.Fatalf("a mainnet deposit-only deployment was refused: %v", err)
	}
}

// Wiring proof: requireCanonical is unit-tested elsewhere; this proves each Provision calls it.
func TestProvisionRefusesEveryChainWithoutCanonicalIngestion(t *testing.T) {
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
		for _, mode := range []config.Mode{config.ModeMainnet, config.ModeTestnet} {
			err := provision(mode)
			if err == nil {
				t.Fatalf("%s %s started with canonical ingestion disabled", mode, name)
			}
			if !strings.Contains(err.Error(), "CANONICAL_ENABLED") {
				t.Fatalf("%s %s refused with %q, which does not name the setting to change",
					mode, name, err)
			}
		}
	}
}

type stubActivationHook struct{}

func (stubActivationHook) WalletActivated(
	context.Context, *gorm.DB, walletallocation.Job, walletallocation.Allocation, time.Time,
) error {
	return nil
}

func TestTronSweepHistoryGate(t *testing.T) {
	if err := tronSweepHistoryGate(nil, ""); err == nil {
		t.Fatal("a missing history lane was accepted; the sweep would run and consolidate nothing")
	} else if !strings.Contains(err.Error(), "TRONSCAN_BASE_URL") {
		t.Fatalf("refused with %q, which does not name the setting to change", err)
	}
	const gap = "Tron wallet history is not composed: Tronscan at TRONSCAN_BASE_URL serves another network"
	if err := tronSweepHistoryGate(nil, gap); err == nil || err.Error() != "TRON_SWEEP_ENABLED=true but "+gap {
		t.Fatalf("a history lane left out by name was refused with %v, want the reason it was left out", err)
	}
	if err := tronSweepHistoryGate(stubActivationHook{}, ""); err != nil {
		t.Fatalf("a composed history lane was refused: %v", err)
	}
}
