package chains

import (
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/gorilla/mux"

	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	bitcoin_routes "fiatless/internal/routes/bitcoin"
	"fiatless/internal/wallets/bitcoin"
	btc_address "fiatless/pkg/blockchains/bitcoin/address"
	bitcoin_client "fiatless/pkg/blockchains/bitcoin/client"
	"fiatless/pkg/wallet"
)

type bitcoinConfig struct {
	Mode        config.Mode `env:"MODE, default=testnet"`
	Mnemonic    string      `env:"BITCOIN_WALLET_MNEMONIC"`
	Passphrase  string      `env:"BITCOIN_WALLET_PASSPHRASE"`
	NodeUrl     string      `env:"BITCOIN_NODE_URL"`
	RPS         float64     `env:"BITCOIN_RPS, default=10"`
	AddressType string      `env:"BITCOIN_WALLET_ADDRESS_TYPE, default=p2tr"`
}

type bitcoinChain struct {
	cfg     bitcoinConfig
	manager *bitcoin.WalletManager
	deps    Deps
}

func (c *bitcoinChain) Name() string { return "Bitcoin" }

func (c *bitcoinChain) Config() any { return &c.cfg }

func (c *bitcoinChain) BlockchainIDs() []uuid.UUID {
	return []uuid.UUID{constants.GetBitcoinBlockchainID(c.network())}
}

func (c *bitcoinChain) Init(d Deps) (bool, error) {
	if c.cfg.Mnemonic == "" {
		return false, nil
	}
	c.deps = d

	addressType, err := parseBitcoinAddressType(c.cfg.AddressType)
	if err != nil {
		return false, err
	}

	// Select generator by address type: P2TR -> BIP86, else default to BIP84.
	var keyGen wallet.KeyGenerator
	if addressType == btc_address.P2TR {
		keyGen = wallet.NewBIP86KeyGenerator(c.cfg.Mnemonic, c.cfg.Passphrase)
	} else {
		keyGen = wallet.NewBIP84KeyGenerator(c.cfg.Mnemonic, c.cfg.Passphrase)
	}

	rpcClient, err := bitcoin_client.NewBitcoinClient(c.cfg.NodeUrl, c.cfg.RPS)
	if err != nil {
		return false, fmt.Errorf("create bitcoin rpc client: %w", err)
	}
	client := bitcoin_client.NewBitcoin(rpcClient, c.network())

	c.manager = bitcoin.NewWalletManager(keyGen, client, d.Repos, c.network(), addressType)
	if err := c.manager.Init(); err != nil {
		return false, fmt.Errorf("initialize bitcoin wallet manager: %w", err)
	}
	return true, nil
}

func (c *bitcoinChain) RegisterRoutes(router *mux.Router) {
	bitcoin_routes.NewHandler(c.manager, c.deps.Repos, c.network()).Register(router)
}

func (c *bitcoinChain) network() models.BitcoinNetwork {
	if c.cfg.Mode == config.ModeMainnet {
		return models.BitcoinMainnet
	}
	return models.BitcoinSignet
}

func parseBitcoinAddressType(s string) (btc_address.BitcoinAddressType, error) {
	switch strings.ToLower(s) {
	case "p2tr":
		return btc_address.P2TR, nil
	case "p2sh":
		return btc_address.P2SH, nil
	case "p2wpkh":
		return btc_address.P2WPKH, nil
	case "p2pkh":
		return btc_address.P2PKH, nil
	default:
		return 0, fmt.Errorf("invalid bitcoin address type: %s. Available types: p2tr, p2sh, p2wpkh, p2pkh", s)
	}
}
