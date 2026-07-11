package chains

import (
	"fmt"

	"github.com/google/uuid"
	"github.com/gorilla/mux"

	xrpl_rpc "github.com/Peersyst/xrpl-go/xrpl/rpc"

	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	xrpl_routes "fiatless/internal/routes/xrpl"
	"fiatless/internal/wallets/xrpl"
	xrpl_client "fiatless/pkg/blockchains/xrpl/client"
	"fiatless/pkg/wallet"
)

type xrplConfig struct {
	Mode       config.Mode `env:"MODE, default=testnet"`
	Mnemonic   string      `env:"XRPL_WALLET_MNEMONIC"`
	Passphrase string      `env:"XRPL_WALLET_PASSPHRASE"`
	NodeUrl    string      `env:"XRPL_NODE_URL"`
	RPS        float64     `env:"XRPL_RPS, default=10"`
}

type xrplChain struct {
	cfg     xrplConfig
	manager *xrpl.WalletManager
	deps    Deps
}

func (c *xrplChain) Name() string { return "XRPL" }

func (c *xrplChain) Config() any { return &c.cfg }

func (c *xrplChain) BlockchainIDs() []uuid.UUID {
	return []uuid.UUID{constants.GetXRPLBlockchainID(c.network())}
}

func (c *xrplChain) Init(d Deps) (bool, error) {
	if c.cfg.Mnemonic == "" {
		return false, nil
	}
	c.deps = d

	client := xrpl_client.NewXRPLClient(&xrpl_rpc.Config{URL: c.cfg.NodeUrl}, c.cfg.RPS)

	c.manager = xrpl.NewWalletManager(wallet.NewBIP44KeyGenerator(c.cfg.Mnemonic, c.cfg.Passphrase), client, d.Repos, c.network())
	if err := c.manager.Init(); err != nil {
		return false, fmt.Errorf("initialize xrpl wallet manager: %w", err)
	}
	return true, nil
}

func (c *xrplChain) RegisterRoutes(router *mux.Router) {
	xrpl_routes.NewHandler(c.manager, c.deps.Repos, c.network()).Register(router)
}

func (c *xrplChain) network() models.XRPLNetwork {
	if c.cfg.Mode == config.ModeMainnet {
		return models.XRPLMainnet
	}
	return models.XRPLTestnet
}
