package chains

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	bitcoinsync "github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin"
	bitcoinruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin/runtime"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	solanaruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/solana/runtime"
	xrplruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/xrpl/runtime"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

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
			Name: code, Symbol: "T",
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
	// The real seeder: the decoder pins the revision it activates, which hand-written rows would not match.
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

func historyContainmentConfig() historybackfill.Config {
	config := historybackfill.DefaultConfig()
	config.WorkerID = "history-containment-test"
	return config
}

// No switch: every chain that composes a runtime composes its history lane.
func TestEveryChainComposesItsHistoryLane(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		namespace string
		reference string
		decimals  int
		compose   func(t *testing.T, db *gorm.DB, networkID uuid.UUID, history historybackfill.Config) (
			err error, worker *historybackfill.Worker, hook *historybackfill.EnrollmentEnqueuer)
	}{
		{
			name:      "solana",
			namespace: solanaruntime.Namespace,
			reference: solanaruntime.DevnetReference,
			decimals:  solanaruntime.NativeDecimals,
			compose: func(t *testing.T, db *gorm.DB, networkID uuid.UUID, history historybackfill.Config) (
				error, *historybackfill.Worker, *historybackfill.EnrollmentEnqueuer) {
				chain := &solanaChain{
					cfg: solanaConfig{
						Mode: config.ModeTestnet, NodeUrl: "http://127.0.0.1:1", RPS: 5,
						Canonical: solanaruntime.Config{
							History: history,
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
				return nil, assets.History.Worker, assets.History.Enrollment
			},
		},
		{
			name:      "xrpl",
			namespace: xrplruntime.Namespace,
			reference: xrplruntime.TestnetReference,
			decimals:  xrplruntime.NativeDecimals,
			compose: func(t *testing.T, db *gorm.DB, networkID uuid.UUID, history historybackfill.Config) (
				error, *historybackfill.Worker, *historybackfill.EnrollmentEnqueuer) {
				chain := &xrplChain{
					cfg: xrplConfig{
						Mode: config.ModeTestnet, NodeUrl: "http://127.0.0.1:1", RPS: 5,
						Canonical: xrplruntime.Config{
							History: history,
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
				return nil, assets.History.Worker, assets.History.Enrollment
			},
		},
		{
			name:      "bitcoin",
			namespace: bitcoinruntime.Namespace,
			reference: bitcoinruntime.SignetReference,
			decimals:  bitcoinruntime.NativeDecimals,
			compose: func(t *testing.T, db *gorm.DB, networkID uuid.UUID, history historybackfill.Config) (
				error, *historybackfill.Worker, *historybackfill.EnrollmentEnqueuer) {
				node, err := bitcoinsync.NewNodeClient(bitcoinsync.NodeConfig{
					Endpoint: "http://127.0.0.1:1", Username: "test", Password: "test",
				})
				if err != nil {
					t.Fatalf("compose the Bitcoin node client: %v", err)
				}
				runtimeConfig := bitcoinruntime.Config{
					History: history,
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
				blocks, err := bitcoinsync.NewRPCSource(node, bitcoinsync.RPCSourceConfig{TestBlocksWithoutProof: true})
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
				return nil, assets.History.Worker, assets.History.Enrollment
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, networkID := historyContainmentNetwork(
				t, tc.name, tc.namespace, tc.reference, tc.decimals)

			err, worker, hook := tc.compose(t, db, networkID, historyContainmentConfig())
			if err != nil {
				t.Fatalf("a complete history configuration did not compose: %v", err)
			}
			if worker == nil || hook == nil {
				t.Fatalf("composed lane has worker=%v hook=%v", worker != nil, hook != nil)
			}
		})
	}
}
