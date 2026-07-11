package chains

import (
	"fmt"
	"math"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/mux"

	solana_rpc "github.com/gagliardetto/solana-go/rpc"

	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	solana_routes "fiatless/internal/routes/solana"
	"fiatless/internal/tasks"
	"fiatless/internal/wallets/solana"
	solana_client "fiatless/pkg/blockchains/solana/client"
	"fiatless/pkg/wallet"
)

type solanaConfig struct {
	Mode       config.Mode `env:"MODE, default=testnet"`
	Mnemonic   string      `env:"SOLANA_WALLET_MNEMONIC"`
	Passphrase string      `env:"SOLANA_WALLET_PASSPHRASE"`
	// NodeUrl has no static default: the right public endpoint depends on
	// MODE, so it is resolved per network in nodeURL().
	NodeUrl string  `env:"SOLANA_NODE_URL"`
	RPS     float64 `env:"SOLANA_RPS, default=10"`
}

type solanaChain struct {
	cfg     solanaConfig
	manager *solana.WalletManager
	deps    Deps
}

func (c *solanaChain) Name() string { return "Solana" }

func (c *solanaChain) Config() any { return &c.cfg }

func (c *solanaChain) BlockchainIDs() []uuid.UUID {
	return []uuid.UUID{constants.GetSolanaBlockchainID(c.network())}
}

func (c *solanaChain) Init(d Deps) (bool, error) {
	if c.cfg.Mnemonic == "" {
		return false, nil
	}
	c.deps = d

	nodeURL := c.nodeURL()
	keyGen := wallet.NewSLIP10Ed25519KeyGenerator(c.cfg.Mnemonic, c.cfg.Passphrase)
	rpcClient := solana_rpc.New(nodeURL)
	if c.cfg.RPS > 0 {
		rpcClient = solana_rpc.NewWithCustomRPCClient(solana_rpc.NewWithRateLimit(nodeURL, int(math.Ceil(c.cfg.RPS))))
	}
	client := solana_client.NewSolana(rpcClient)

	c.manager = solana.NewWalletManager(keyGen, client, d.Repos, c.network())
	if err := c.manager.Init(); err != nil {
		return false, fmt.Errorf("initialize solana wallet manager: %w", err)
	}
	return true, nil
}

func (c *solanaChain) RegisterRoutes(router *mux.Router) {
	solana_routes.NewHandler(c.manager, c.deps.Repos, c.network()).Register(router)
}

func (c *solanaChain) Tasks() []tasks.Task {
	return []tasks.Task{
		c.deps.TaskFactory.CreateSolanaTransactionsTask(constants.GetSolanaBlockchainID(c.network()), 12*time.Hour, 30*time.Second, c.manager, c.deps.Repos),
	}
}

func (c *solanaChain) network() models.SolanaNetwork {
	if c.cfg.Mode == config.ModeMainnet {
		return models.SolanaMainnet
	}
	return models.SolanaDevnet
}

// nodeURL returns the configured RPC URL, or the public endpoint for the
// active network when unset — mainnet-beta on mainnet, devnet on testnet.
func (c *solanaChain) nodeURL() string {
	if c.cfg.NodeUrl != "" {
		return c.cfg.NodeUrl
	}
	if c.network() == models.SolanaMainnet {
		return "https://api.mainnet-beta.solana.com"
	}
	return "https://api.devnet.solana.com"
}
