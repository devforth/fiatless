package chains

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/mux"

	"fiatless/internal/applog"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	ethereum_routes "fiatless/internal/routes/ethereum"
	"fiatless/internal/tasks"
	evm_wallet "fiatless/internal/wallets/evm"
	"fiatless/internal/walletsync"
	evm_sync "fiatless/internal/walletsync/evm"
	"fiatless/pkg/blockchains/ethereum"
	eth_client "fiatless/pkg/blockchains/ethereum/utils/client"
	"fiatless/pkg/registry"
	"fiatless/pkg/services/etherscan"
	"fiatless/pkg/utils"
	"fiatless/pkg/wallet"
)

// evmConfig holds every EVM-compatible chain's settings. Ethereum and BSC are
// modeled as one module because they share a single chain-ID-keyed registry and
// one /evm route group; the dynamic EVM chains loaded from the database join the
// same registry, reusing the Ethereum mnemonic for key derivation.
type evmConfig struct {
	Mode config.Mode `env:"MODE, default=testnet"`

	EthereumMnemonic   string  `env:"ETHEREUM_WALLET_MNEMONIC"`
	EthereumPassphrase string  `env:"ETHEREUM_WALLET_PASSPHRASE"`
	EthereumNodeUrl    string  `env:"ETHEREUM_NODE_URL"`
	EthereumRPS        float64 `env:"ETHEREUM_RPS, default=10"`
	EtherscanAPIKey    string  `env:"ETHERSCAN_API_KEY"`

	BSCMnemonic   string  `env:"BSC_WALLET_MNEMONIC"`
	BSCPassphrase string  `env:"BSC_WALLET_PASSPHRASE"`
	BSCNodeUrl    string  `env:"BSC_NODE_URL"`
	BSCRPS        float64 `env:"BSC_RPS, default=10"`

	DynamicEVMRPS float64 `env:"DYNAMIC_EVM_RPS, default=10"`

	// Wallet history sync (internal/walletsync) through Etherscan V2. The
	// global flag covers built-in Ethereum/BSC; dynamic chains additionally
	// opt in via blockchains.meta.indexer.
	WalletSyncEnabled       bool    `env:"EVM_WALLET_SYNC_ENABLED, default=false"`
	EtherscanBaseURL        string  `env:"ETHERSCAN_BASE_URL, default=https://api.etherscan.io/v2/api"`
	EtherscanRPS            float64 `env:"ETHERSCAN_RPS, default=2"`
	EtherscanPageSize       int     `env:"ETHERSCAN_PAGE_SIZE, default=100"`
	EtherscanMaxPages       int     `env:"ETHERSCAN_MAX_PAGES_PER_RUN, default=5"`
	WalletSyncConfirmations int64   `env:"EVM_WALLET_SYNC_CONFIRMATIONS, default=12"`
}

// evmIndexerMeta is the optional blockchains.meta.indexer block a dynamic EVM
// chain uses to opt into wallet history sync. It stores the NAME of the env
// var holding the API key, never the key itself.
type evmIndexerMeta struct {
	Enabled       bool   `json:"enabled"`
	Provider      string `json:"provider"`
	BaseURL       string `json:"base_url"`
	APIKeyEnv     string `json:"api_key_env"`
	Confirmations int64  `json:"confirmations"`
}

type evmChain struct {
	cfg      evmConfig
	registry *registry.Registry
	deps     Deps

	// builtinChainIDs marks the config-wired chains (Ethereum/BSC), which use
	// the global Etherscan settings; dynamic chains need meta.indexer.
	builtinChainIDs map[int64]bool
	// dynamicIndexer holds the decoded meta.indexer of dynamic chains that
	// opted into sync, keyed by numeric EVM chain id.
	dynamicIndexer map[int64]evmIndexerMeta

	engine  *walletsync.Engine
	sources map[int64]walletsync.Source
}

func (c *evmChain) Name() string { return "EVM (Ethereum/BSC)" }

func (c *evmChain) Config() any { return &c.cfg }

func (c *evmChain) BlockchainIDs() []uuid.UUID {
	return []uuid.UUID{
		constants.GetEthereumBlockchainID(c.ethNetwork()),
		constants.GetBSCBlockchainID(c.bscNetwork()),
	}
}

// Init wires Ethereum, BSC and the database-driven dynamic chains into a single
// registry. The chain is enabled when at least one manager ends up registered.
func (c *evmChain) Init(d Deps) (bool, error) {
	c.deps = d
	c.registry = registry.NewRegistry()
	c.builtinChainIDs = make(map[int64]bool)
	c.dynamicIndexer = make(map[int64]evmIndexerMeta)

	if c.cfg.EthereumMnemonic != "" {
		if err := c.addEthereum(d); err != nil {
			return false, err
		}
	}
	if c.cfg.BSCMnemonic != "" {
		if err := c.addBSC(d); err != nil {
			return false, err
		}
	}
	c.addDynamic(d)
	c.initWalletSync(d)

	return c.registry.HasEVMManagers(), nil
}

func (c *evmChain) RegisterRoutes(router *mux.Router) {
	var backfill ethereum_routes.WalletBackfillTrigger
	if c.engine != nil {
		backfill = c.scheduleBackfill
	}
	ethereum_routes.NewHandler(c.registry, c.deps.Repos, c.deps.Scheduler, c.deps.TaskFactory, backfill).Register(router)
}

func (c *evmChain) Tasks() []tasks.Task {
	var out []tasks.Task
	for _, manager := range c.registry.GetEVMManagers() {
		if manager.GetEthClient() == nil {
			continue
		}
		out = append(out, c.deps.TaskFactory.CreateEVMBlocksTask(manager.GetBlockchainID(), 30*time.Second, 30*time.Second, manager, c.deps.Repos))
	}
	for _, source := range c.sources {
		out = append(out, c.deps.TaskFactory.CreateWalletSyncTask(source, c.engine, 5*time.Minute, time.Minute))
	}
	return out
}

// initWalletSync builds one history source per eligible EVM chain. Built-in
// chains ride the global Etherscan V2 settings; dynamic chains must opt in
// via meta.indexer (decoded by addDynamic) and may override the base URL, the
// API key env var and the confirmation lag.
func (c *evmChain) initWalletSync(d Deps) {
	if !c.cfg.WalletSyncEnabled {
		return
	}
	c.engine = walletsync.NewEngine(d.Repos, walletsync.DefaultLimits())
	c.sources = make(map[int64]walletsync.Source)

	defaultClient := etherscan.NewClient(c.cfg.EtherscanBaseURL, c.cfg.EtherscanAPIKey, c.cfg.EtherscanRPS, nil)
	for chainID, manager := range c.registry.GetEVMManagers() {
		if manager.GetEthClient() == nil {
			continue
		}
		client := defaultClient
		confirmations := c.cfg.WalletSyncConfirmations
		if !c.builtinChainIDs[chainID] {
			im, ok := c.dynamicIndexer[chainID]
			if !ok {
				continue
			}
			if im.Confirmations > 0 {
				confirmations = im.Confirmations
			}
			if im.BaseURL != "" || im.APIKeyEnv != "" {
				key := c.cfg.EtherscanAPIKey
				if im.APIKeyEnv != "" {
					key = os.Getenv(im.APIKeyEnv)
				}
				client = etherscan.NewClient(im.BaseURL, key, c.cfg.EtherscanRPS, nil)
			}
		}

		mgr := manager
		c.sources[chainID] = evm_sync.NewSource(
			chainID,
			mgr.GetBlockchainID(),
			func() ([]string, error) { return evmWalletAddresses(mgr) },
			func(ctx context.Context) (uint64, error) { return mgr.GetEthClient().LatestBlockNumber(ctx) },
			client,
			d.Repos,
			evm_sync.Config{
				Confirmations: confirmations,
				PageSize:      c.cfg.EtherscanPageSize,
				MaxPages:      c.cfg.EtherscanMaxPages,
			},
		)
	}
}

// evmWalletAddresses lists the manager's wallets in ledger form (EIP-55
// checksummed), the exact strings the block scanner writes to the ledger.
func evmWalletAddresses(manager registry.EVMWalletManager) ([]string, error) {
	wallets, err := manager.GetWallets(false)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(wallets))
	for _, w := range wallets {
		if w.GetAddress() == nil {
			continue
		}
		out = append(out, w.GetAddress().String())
	}
	return out, nil
}

// scheduleBackfill launches the one-time history download for a freshly
// created wallet. Best-effort by design: on any failure the recurring sync
// task still picks the wallet up on its next cycle.
func (c *evmChain) scheduleBackfill(chainID int64, address string) {
	source, ok := c.sources[chainID]
	if !ok {
		return
	}
	task := c.deps.TaskFactory.CreateWalletBackfillTask(source, c.engine, address, 10*time.Minute)
	if err := tasks.Schedule(c.deps.Scheduler, task); err != nil {
		applog.L().Warn("failed to schedule wallet backfill", "chain_id", chainID, "address", address, "err", err)
	}
}

func (c *evmChain) addEthereum(d Deps) error {
	network := c.ethNetwork()
	chainID := getEVMChainID(network)
	blockchainID := constants.GetEthereumBlockchainID(network)

	rpcClient, err := eth_client.NewEthereumClient(c.cfg.EthereumNodeUrl, c.cfg.EthereumRPS)
	if err != nil {
		return fmt.Errorf("create ethereum rpc client: %w", err)
	}
	// The scanner's internal-transaction enrichment goes through the same
	// Etherscan V2 API as the wallet history sync; pinning chainID here also
	// makes testnet mode stop querying the mainnet endpoint (a V1 leftover).
	etherscanClient := etherscan.NewClient(c.cfg.EtherscanBaseURL, c.cfg.EtherscanAPIKey, c.cfg.EtherscanRPS, nil)
	ethClient := ethereum.NewEthereum(rpcClient, ethereum.NewEtherscanInternalTxProvider(etherscanClient, chainID), chainID)

	manager := evm_wallet.NewWalletManager(wallet.NewBIP44KeyGenerator(c.cfg.EthereumMnemonic, c.cfg.EthereumPassphrase), ethClient, d.Repos, blockchainID, utils.EthereumCoinType)
	if err := manager.Init(); err != nil {
		return fmt.Errorf("initialize ethereum wallet manager: %w", err)
	}
	c.registry.RegisterEVMManager(chainID, manager)
	c.builtinChainIDs[chainID] = true
	return nil
}

func (c *evmChain) addBSC(d Deps) error {
	network := c.bscNetwork()
	chainID := getBSCChainID(network)
	blockchainID := constants.GetBSCBlockchainID(network)

	rpcClient, err := eth_client.NewEthereumClient(c.cfg.BSCNodeUrl, c.cfg.BSCRPS)
	if err != nil {
		return fmt.Errorf("create bsc rpc client: %w", err)
	}
	bscClient := ethereum.NewEthereum(rpcClient, nil, chainID)

	manager := evm_wallet.NewWalletManager(wallet.NewBIP44KeyGenerator(c.cfg.BSCMnemonic, c.cfg.BSCPassphrase), bscClient, d.Repos, blockchainID, utils.EthereumCoinType)
	if err := manager.Init(); err != nil {
		return fmt.Errorf("initialize bsc wallet manager: %w", err)
	}
	c.registry.RegisterEVMManager(chainID, manager)
	c.builtinChainIDs[chainID] = true
	return nil
}

// addDynamic registers EVM chains configured at runtime in the database. It is
// best-effort: a misconfigured row is logged and skipped rather than failing
// process startup, matching the previous behaviour.
func (c *evmChain) addDynamic(d Deps) {
	ctx := context.Background()
	blockchains, err := d.Repos.Blockchain.GetActiveBlockchains(ctx, &models.Blockchain{Network: "EVM"})
	if err != nil {
		applog.L().Warn("failed to load dynamic EVM blockchains", "err", err)
		return
	}

	for _, bc := range blockchains {
		if bc.Meta == nil {
			continue
		}
		var meta map[string]interface{}
		if err := json.Unmarshal([]byte(*bc.Meta), &meta); err != nil {
			applog.L().Warn("failed to unmarshal blockchain meta", "blockchain", bc.ID, "err", err)
			continue
		}

		chainIDFloat, ok := meta["chain_id"].(float64)
		if !ok {
			continue
		}
		chainID := int64(chainIDFloat)

		rpcURL, ok := meta["rpc_url"].(string)
		if !ok {
			continue
		}

		rpcClient, err := eth_client.NewEthereumClient(rpcURL, c.cfg.DynamicEVMRPS)
		if err != nil {
			applog.L().Warn("failed to create ethereum rpc client", "blockchain", bc.ID, "err", err)
			continue
		}

		ethClient := ethereum.NewEthereum(rpcClient, nil, chainID)

		coinType := utils.EthereumCoinType
		if slip44Float, ok := meta["slip44"].(float64); ok {
			coinType = uint32(slip44Float)
		}

		manager := evm_wallet.NewWalletManager(wallet.NewBIP44KeyGenerator(c.cfg.EthereumMnemonic, c.cfg.EthereumPassphrase), ethClient, d.Repos, bc.ID, coinType)
		if err := manager.Init(); err != nil {
			applog.L().Warn("failed to initialize wallet manager", "blockchain", bc.ID, "err", err)
			continue
		}
		c.registry.RegisterEVMManager(chainID, manager)

		// Wallet history sync is opt-in per dynamic chain: an explicit
		// meta.indexer block, never inferred from chains.json explorers.
		if rawIndexer, ok := meta["indexer"]; ok {
			b, err := json.Marshal(rawIndexer)
			if err != nil {
				continue
			}
			var im evmIndexerMeta
			if err := json.Unmarshal(b, &im); err != nil {
				applog.L().Warn("failed to decode blockchain meta.indexer", "blockchain", bc.ID, "err", err)
				continue
			}
			if im.Enabled && im.Provider == string(walletsync.ProviderEtherscanV2) {
				c.dynamicIndexer[chainID] = im
			}
		}
	}
}

func (c *evmChain) ethNetwork() models.EthereumNetwork {
	if c.cfg.Mode == config.ModeMainnet {
		return models.EthereumMainnet
	}
	return models.EthereumTestnetSepolia
}

func (c *evmChain) bscNetwork() models.BSCNetwork {
	if c.cfg.Mode == config.ModeMainnet {
		return models.BSCMainnet
	}
	return models.BSCTestnet
}

func getEVMChainID(network models.EthereumNetwork) int64 {
	switch network {
	case models.EthereumMainnet:
		return 1
	case models.EthereumTestnetSepolia:
		return 11155111
	}
	return 1
}

func getBSCChainID(network models.BSCNetwork) int64 {
	switch network {
	case models.BSCMainnet:
		return 56
	case models.BSCTestnet:
		return 97
	}
	return 56
}
