package chains

import (
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/mux"

	"fiatless/internal/applog"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	tron_routes "fiatless/internal/routes/tron"
	"fiatless/internal/tasks"
	"fiatless/internal/wallets/tron"
	"fiatless/internal/walletsync"
	tron_sync "fiatless/internal/walletsync/tron"
	tron_client "fiatless/pkg/blockchains/tron/client"
	tron_grpc "fiatless/pkg/blockchains/tron/client/grpc"
	"fiatless/pkg/services/tronscan"
	"fiatless/pkg/wallet"
)

type tronConfig struct {
	Mode       config.Mode `env:"MODE, default=testnet"`
	Mnemonic   string      `env:"TRON_WALLET_MNEMONIC"`
	Passphrase string      `env:"TRON_WALLET_PASSPHRASE"`
	// NodeAddress has no static default: the right gRPC endpoint depends on
	// MODE, so it is resolved per network in nodeAddress().
	NodeAddress string  `env:"TRON_NODE_ADDRESS"`
	NodeTLS     bool    `env:"TRON_NODE_TLS, default=false"`
	NodeAPIKey  string  `env:"TRON_API_KEY"`
	RPS         float64 `env:"TRON_RPS, default=10"`

	// Wallet history sync (internal/walletsync) through the Tronscan API.
	WalletSyncEnabled bool `env:"TRON_WALLET_SYNC_ENABLED, default=false"`
	// TronscanBaseURL has no static default: mainnet and Nile have different
	// Tronscan hosts, so it is resolved per network in tronscanBaseURL().
	TronscanBaseURL   string  `env:"TRONSCAN_BASE_URL"`
	TronscanAPIKey    string  `env:"TRONSCAN_API_KEY"`
	TronscanRPS       float64 `env:"TRONSCAN_RPS, default=5"`
	TronscanPageSize  int     `env:"TRONSCAN_PAGE_SIZE, default=50"`
	TronscanMaxPages  int     `env:"TRONSCAN_MAX_PAGES_PER_RUN, default=5"`
	TronscanOverlapMS int64   `env:"TRONSCAN_OVERLAP_MS, default=300000"`
}

type tronChain struct {
	cfg     tronConfig
	manager *tron.WalletManager
	deps    Deps

	engine *walletsync.Engine
	source walletsync.Source
}

func (c *tronChain) Name() string { return "Tron" }

func (c *tronChain) Config() any { return &c.cfg }

func (c *tronChain) BlockchainIDs() []uuid.UUID {
	return []uuid.UUID{constants.GetTronBlockchainID(c.network())}
}

func (c *tronChain) Init(d Deps) (bool, error) {
	if c.cfg.Mnemonic == "" {
		return false, nil
	}
	c.deps = d

	grpcClient, err := tron_grpc.NewTronClient(c.nodeAddress(), c.cfg.RPS, c.cfg.NodeTLS, c.cfg.NodeAPIKey)
	if err != nil {
		return false, fmt.Errorf("create tron grpc client: %w", err)
	}
	client := tron_client.NewTron(grpcClient)

	c.manager = tron.NewWalletManager(wallet.NewBIP44KeyGenerator(c.cfg.Mnemonic, c.cfg.Passphrase), client, d.Repos, c.network())
	if err := c.manager.Init(); err != nil {
		return false, fmt.Errorf("initialize tron wallet manager: %w", err)
	}
	c.initWalletSync(d)
	return true, nil
}

// initWalletSync builds the Tronscan history source for this Tron blockchain
// when TRON_WALLET_SYNC_ENABLED is set.
func (c *tronChain) initWalletSync(d Deps) {
	if !c.cfg.WalletSyncEnabled {
		return
	}
	trxTokenID, err := uuid.Parse(constants.GetTRXTokenID(c.network()))
	if err != nil {
		applog.L().Warn("tron wallet sync disabled: bad TRX token id", "err", err)
		return
	}
	c.engine = walletsync.NewEngine(d.Repos, walletsync.DefaultLimits())
	client := tronscan.NewClient(c.tronscanBaseURL(), c.cfg.TronscanAPIKey, c.cfg.TronscanRPS, nil)
	manager := c.manager
	c.source = tron_sync.NewSource(
		constants.GetTronBlockchainID(c.network()),
		trxTokenID,
		func() ([]string, error) { return tronWalletAddresses(manager) },
		client,
		d.Repos,
		tron_sync.Config{
			OverlapMS: c.cfg.TronscanOverlapMS,
			PageSize:  c.cfg.TronscanPageSize,
			MaxPages:  c.cfg.TronscanMaxPages,
		},
	)
}

// tronWalletAddresses lists the manager's wallets in base58 ledger form — the
// exact strings the block scanner writes to transactions.to_address.
func tronWalletAddresses(manager *tron.WalletManager) ([]string, error) {
	addrs, err := manager.GetAllAddresses()
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(addrs))
	for i := range addrs {
		out = append(out, addrs[i].String())
	}
	return out, nil
}

func (c *tronChain) RegisterRoutes(router *mux.Router) {
	var backfill tron_routes.WalletBackfillTrigger
	if c.engine != nil {
		backfill = c.scheduleBackfill
	}
	tron_routes.NewHandler(c.manager, c.deps.Repos, c.network(), c.deps.Scheduler, c.deps.TaskFactory, backfill).Register(router)
}

// scheduleBackfill launches the one-time history download for a freshly
// created Tron wallet. Best-effort: on failure the recurring sync task picks
// the wallet up on its next cycle.
func (c *tronChain) scheduleBackfill(address string) {
	if c.source == nil {
		return
	}
	task := c.deps.TaskFactory.CreateWalletBackfillTask(c.source, c.engine, address, 10*time.Minute)
	if err := tasks.Schedule(c.deps.Scheduler, task); err != nil {
		applog.L().Warn("failed to schedule tron wallet backfill", "address", address, "err", err)
	}
}

func (c *tronChain) network() models.TronNetwork {
	if c.cfg.Mode == config.ModeMainnet {
		return models.TronMainnet
	}
	return models.TronTestnetNile
}

// nodeAddress returns the configured gRPC endpoint, or the public TronGrid
// endpoint for the active network when unset — mainnet on mainnet, Nile
// testnet otherwise.
func (c *tronChain) nodeAddress() string {
	if c.cfg.NodeAddress != "" {
		return c.cfg.NodeAddress
	}
	if c.network() == models.TronMainnet {
		return "grpc.trongrid.io:50051"
	}
	return "grpc.nile.trongrid.io:50051"
}

// tronscanBaseURL returns the configured Tronscan API base, or the public host
// for the active network when unset. Mainnet and Nile are served by different
// Tronscan deployments, so a single static default would be wrong in one mode.
func (c *tronChain) tronscanBaseURL() string {
	if c.cfg.TronscanBaseURL != "" {
		return c.cfg.TronscanBaseURL
	}
	if c.network() == models.TronMainnet {
		return "https://apilist.tronscanapi.com"
	}
	return "https://nileapi.tronscan.org"
}

func (c *tronChain) Tasks() []tasks.Task {
	out := []tasks.Task{
		c.deps.TaskFactory.CreateTronBlocksTask(constants.GetTronBlockchainID(c.network()), 1*time.Hour, 30*time.Second, c.manager, c.deps.Repos),
	}
	if c.source != nil {
		out = append(out, c.deps.TaskFactory.CreateWalletSyncTask(c.source, c.engine, 5*time.Minute, time.Minute))
	}
	return out
}
