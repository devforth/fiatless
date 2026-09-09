package chains

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/sethvargo/go-envconfig"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	bitcoinsync "fiatless/internal/chainsync/bitcoin"
	bitcoinruntime "fiatless/internal/chainsync/bitcoin/runtime"
	"fiatless/internal/chainsync/provisioning"
	solanaruntime "fiatless/internal/chainsync/solana/runtime"
	xrplruntime "fiatless/internal/chainsync/xrpl/runtime"
	"fiatless/internal/config"
	"fiatless/internal/historybackfill"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
)

// These tests pin the U0 containment (docs/V1-DEFINITION-OF-DONE.md) for the
// disabled history worker: wallet activation enqueues durable history jobs
// through the ActivationHook whether or not anything drains them, so a chain
// that composes the enqueuer beside a disabled worker leaves every deposit
// wallet at history_sync_status='pending' — the value six consolidation
// queries require to be 'completed' — while every task and listener reports
// healthy.
//
// The refusal is deliberately not mainnet-only. A testnet soak with no drain
// sweeps exactly as little, and reports it exactly as quietly.

func historyContainmentNetwork(
	t *testing.T, code, namespace, reference string, decimals int,
) (*gorm.DB, uuid.UUID) {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	network := models.BlockchainNetwork(models.SolanaDevnet)
	switch namespace {
	case xrplruntime.Namespace:
		network = models.BlockchainNetwork(models.XRPLTestnet)
	case bitcoinruntime.Namespace:
		network = models.BlockchainNetwork(models.BitcoinSignet)
	}
	rows := []any{
		&models.Coin{
			ID: coinID, Code: code + "-" + coinID.String(),
			Name: code, Symbol: "T", IsActive: true,
		},
		&models.Chain{
			ID: chainID, Code: code + "-" + chainID.String(),
			Name: code, Symbol: "T", NativeCoinID: &coinID, IsActive: true,
		},
		&models.Blockchain{
			ID: blockchainID, ChainID: chainID, Name: code, Symbol: "T",
			Network: network,
		},
	}
	for _, row := range rows {
		if err := db.Omit(clause.Associations).Create(row).Error; err != nil {
			t.Fatalf("seed %s network %T: %v", code, row, err)
		}
	}
	// The REAL seeder, because the history decoder is pinned to the allowlist
	// revision it activates: a fixture that wrote those rows itself would prove
	// composition against a snapshot no deployment has.
	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: namespace, Reference: reference,
		NativeDecimals: decimals, RequiredConfirmations: 1,
		ProvisioningReason: "history containment test",
		VerificationSource: "test",
	}}, "history-containment-test"); err != nil {
		t.Fatalf("seed canonical %s configuration: %v", code, err)
	}
	return db, blockchainID
}

func historyContainmentConfig(enabled bool) historybackfill.Config {
	config := historybackfill.DefaultConfig()
	config.Enabled = enabled
	config.WorkerID = "history-containment-test"
	return config
}

func TestDisabledHistoryWorkerRefusesChainComposition(t *testing.T) {
	cases := []struct {
		name      string
		namespace string
		reference string
		decimals  int
		compose   func(t *testing.T, db *gorm.DB, networkID uuid.UUID, history historybackfill.Config) (
			err error, worker *historybackfill.Worker, hook *historybackfill.ActivationEnqueuer)
	}{
		{
			name:      "solana",
			namespace: solanaruntime.Namespace,
			reference: solanaruntime.DevnetReference,
			decimals:  solanaruntime.NativeDecimals,
			compose: func(t *testing.T, db *gorm.DB, networkID uuid.UUID, history historybackfill.Config) (
				error, *historybackfill.Worker, *historybackfill.ActivationEnqueuer) {
				chain := &solanaChain{
					cfg: solanaConfig{
						Mode: config.ModeTestnet, NodeUrl: "http://127.0.0.1:1", RPS: 5,
						Canonical: solanaruntime.Config{
							HistoryMaximumAttempts: 10,
							History:                history,
						},
					},
					deps: Deps{DB: db},
				}
				discovery, blocks, err := chain.historySources()
				if err != nil {
					t.Fatalf("compose the Solana history sources: %v", err)
				}
				assets, err := solanaruntime.LoadAssets(
					context.Background(), db, solanaruntime.Network{
						BlockchainID: networkID, HistoryDiscovery: discovery, HistoryBlocks: blocks,
					}, chain.cfg.Canonical)
				if err != nil || assets.History == nil {
					return err, nil, nil
				}
				return nil, assets.History.Worker, assets.History.Activation
			},
		},
		{
			name:      "xrpl",
			namespace: xrplruntime.Namespace,
			reference: xrplruntime.TestnetReference,
			decimals:  xrplruntime.NativeDecimals,
			compose: func(t *testing.T, db *gorm.DB, networkID uuid.UUID, history historybackfill.Config) (
				error, *historybackfill.Worker, *historybackfill.ActivationEnqueuer) {
				chain := &xrplChain{
					cfg: xrplConfig{
						Mode: config.ModeTestnet, NodeUrl: "http://127.0.0.1:1", RPS: 5,
						Canonical: xrplruntime.Config{
							HistoryMaximumAttempts: 10,
							History:                history,
						},
					},
					deps: Deps{DB: db},
				}
				discovery, ledgers, err := chain.historySources()
				if err != nil {
					t.Fatalf("compose the XRPL history sources: %v", err)
				}
				assets, err := xrplruntime.LoadAssets(
					context.Background(), db, xrplruntime.Network{
						BlockchainID: networkID, Reference: xrplruntime.TestnetReference,
						HistoryDiscovery: discovery, HistoryLedgers: ledgers,
					}, chain.cfg.Canonical)
				if err != nil || assets.History == nil {
					return err, nil, nil
				}
				return nil, assets.History.Worker, assets.History.Activation
			},
		},
		{
			name:      "bitcoin",
			namespace: bitcoinruntime.Namespace,
			reference: bitcoinruntime.SignetReference,
			decimals:  bitcoinruntime.NativeDecimals,
			compose: func(t *testing.T, db *gorm.DB, networkID uuid.UUID, history historybackfill.Config) (
				error, *historybackfill.Worker, *historybackfill.ActivationEnqueuer) {
				node, err := bitcoinsync.NewNodeClient(bitcoinsync.NodeConfig{
					Endpoint: "http://127.0.0.1:1", Username: "test", Password: "test",
				})
				if err != nil {
					t.Fatalf("compose the Bitcoin node client: %v", err)
				}
				runtimeConfig := bitcoinruntime.Config{
					HistoryMaximumAttempts: 10, History: history,
				}
				chain := &bitcoinChain{
					cfg: bitcoinConfig{
						Mode: config.ModeTestnet, HistoryIndexURL: "http://127.0.0.1:1",
						HistoryIndexRPS: 2, Canonical: runtimeConfig,
					},
					deps: Deps{DB: db},
				}
				discovery, err := chain.historyDiscovery()
				if err != nil {
					t.Fatalf("compose the Bitcoin history discovery: %v", err)
				}
				blocks, err := bitcoinsync.NewRPCSource(node, bitcoinsync.RPCSourceConfig{})
				if err != nil {
					t.Fatalf("compose the Bitcoin history block source: %v", err)
				}
				assets, err := bitcoinruntime.LoadAssets(
					context.Background(), db, blocks, bitcoinruntime.Network{
						BlockchainID: networkID, HistoryDiscovery: discovery,
					}, runtimeConfig)
				if err != nil || assets.History == nil {
					return err, nil, nil
				}
				return nil, assets.History.Worker, assets.History.Activation
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, networkID := historyContainmentNetwork(
				t, tc.name, tc.namespace, tc.reference, tc.decimals)

			// Negative: the enqueuer half never comes into existence, so nothing
			// can be scheduled and no listener sees a half-composed lane.
			err, worker, hook := tc.compose(t, db, networkID, historyContainmentConfig(false))
			if err == nil {
				t.Fatal("a disabled history worker composed a chain history lane")
			}
			for _, phrase := range []string{
				"HISTORY_BACKFILL_WORKER_ENABLED=false is refused",
				"ActivationHook",
				"history_sync_status='pending'",
				"HISTORY_BACKFILL_WORKER_ENABLED=true",
				"docs/V1-DEFINITION-OF-DONE.md",
			} {
				if !strings.Contains(err.Error(), phrase) {
					t.Fatalf("refusal must name %q, got %v", phrase, err)
				}
			}
			if worker != nil || hook != nil {
				t.Fatalf("refused composition left worker=%v hook=%v", worker != nil, hook != nil)
			}

			// Positive: the same deployment with the worker on composes BOTH
			// halves through the same call Provision makes, so the refusal is a
			// gate rather than a lane nobody can start.
			err, worker, hook = tc.compose(t, db, networkID, historyContainmentConfig(true))
			if err != nil {
				t.Fatalf("a complete history configuration did not compose: %v", err)
			}
			if worker == nil || hook == nil {
				t.Fatalf("composed lane has worker=%v hook=%v", worker != nil, hook != nil)
			}
		})
	}
}

// TestHistoryWorkerSwitchReachesEveryChainConfig proves the refused value is
// reachable from the environment on every chain that composes a history lane —
// the refusal above is only containment if the operator can actually set it.
func TestHistoryWorkerSwitchReachesEveryChainConfig(t *testing.T) {
	t.Setenv("HISTORY_BACKFILL_WORKER_ENABLED", "false")
	var (
		solana  solanaConfig
		xrpl    xrplConfig
		tron    tronConfig
		evm     evmConfig
		bitcoin bitcoinConfig
	)
	loaded := map[string]*bool{}
	for name, target := range map[string]any{
		"solana": &solana, "xrpl": &xrpl, "tron": &tron, "evm": &evm,
		"bitcoin": &bitcoin,
	} {
		if err := envconfig.Process(context.Background(), target); err != nil {
			t.Fatalf("process %s config: %v", name, err)
		}
	}
	loaded["solana"] = &solana.Canonical.History.Enabled
	loaded["xrpl"] = &xrpl.Canonical.History.Enabled
	loaded["tron"] = &tron.Canonical.History.Enabled
	loaded["evm"] = &evm.CanonicalRuntime.History.Enabled
	loaded["bitcoin"] = &bitcoin.Canonical.History.Enabled
	for name, enabled := range loaded {
		if *enabled {
			t.Fatalf("%s ignored HISTORY_BACKFILL_WORKER_ENABLED=false", name)
		}
		loadedConfig := historybackfill.Config{Enabled: *enabled}
		if err := loadedConfig.Validate(); err == nil ||
			!strings.Contains(err.Error(), "HISTORY_BACKFILL_WORKER_ENABLED=false is refused") {
			t.Fatalf("%s: loaded switch is not the refused one: %v", name, err)
		}
	}
}
