package chains

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/evm/runtimeconfig"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/wallet"
	"github.com/devforth/fiatless/application/backend/internal/wallets/walletmgr"
)

// Stored in chain_signer_bindings and compared at every startup: changing it is a custody change.
const localSignerProfile = "local"

// A network whose wallet seed phrase this process holds and the setting that supplied it. Never any part of the seed.
type HeldSeed struct {
	Network, Setting string
}

// One wallet seed setting and its passphrase; the values never leave this package.
type seedSetting struct {
	network, setting, passphraseSetting, mnemonic, passphrase string
}

func (c *evmChain) ethereumSeed() seedSetting {
	return seedSetting{network: "Ethereum", setting: "ETHEREUM_WALLET_MNEMONIC",
		passphraseSetting: "ETHEREUM_WALLET_PASSPHRASE",
		mnemonic:          c.cfg.EthereumMnemonic, passphrase: c.cfg.EthereumPassphrase}
}

func (c *evmChain) bscSeed() seedSetting {
	return seedSetting{network: "BSC", setting: "BSC_WALLET_MNEMONIC", passphraseSetting: "BSC_WALLET_PASSPHRASE",
		mnemonic: c.cfg.BSCMnemonic, passphrase: c.cfg.BSCPassphrase}
}

func (c *tronChain) seed() seedSetting {
	return seedSetting{network: "Tron", setting: "TRON_WALLET_MNEMONIC", passphraseSetting: "TRON_WALLET_PASSPHRASE",
		mnemonic: c.cfg.Mnemonic, passphrase: c.cfg.Passphrase}
}

func (c *solanaChain) seed() seedSetting {
	return seedSetting{network: "Solana", setting: "SOLANA_WALLET_MNEMONIC",
		passphraseSetting: "SOLANA_WALLET_PASSPHRASE",
		mnemonic:          c.cfg.Mnemonic, passphrase: c.cfg.Passphrase}
}

func (c *xrplChain) seed() seedSetting {
	return seedSetting{network: "XRPL", setting: "XRPL_WALLET_MNEMONIC", passphraseSetting: "XRPL_WALLET_PASSPHRASE",
		mnemonic: c.cfg.Mnemonic, passphrase: c.cfg.Passphrase}
}

func (c *bitcoinChain) seed() seedSetting {
	return seedSetting{network: "Bitcoin", setting: "BITCOIN_WALLET_MNEMONIC",
		passphraseSetting: "BITCOIN_WALLET_PASSPHRASE",
		mnemonic:          c.cfg.Mnemonic, passphrase: c.cfg.Passphrase}
}

// From the configuration, so a chain left out still reports the seed its process holds.
func HeldSeeds(chain Chain) []HeldSeed {
	var seeds []seedSetting
	switch c := chain.(type) {
	case *evmChain:
		seeds = []seedSetting{c.ethereumSeed(), c.bscSeed()}
	case interface{ seed() seedSetting }:
		seeds = []seedSetting{c.seed()}
	}
	var held []HeldSeed
	for _, seed := range seeds {
		if seed.mnemonic != "" {
			held = append(held, seed.held())
		}
	}
	return held
}

// Every signer profile this mode resolves, from the catalog: its seed is held whether or not a network composed.
func DynamicHeldSeeds(catalog *runtimeconfig.DynamicProfileCatalog, mode config.Mode) []HeldSeed {
	var held []HeldSeed
	for _, signer := range catalog.Signers() {
		mnemonic := os.Getenv(signer.MnemonicEnv)
		if signer.Environment != string(mode) || strings.TrimSpace(mnemonic) == "" {
			continue
		}
		held = append(held, seedSetting{
			network: "dynamic EVM signer profile " + signer.ID, setting: signer.MnemonicEnv,
			passphraseSetting: signer.PassphraseEnv, mnemonic: mnemonic, passphrase: os.Getenv(signer.PassphraseEnv),
		}.held())
	}
	return held
}

func (s seedSetting) held() HeldSeed {
	return HeldSeed{Network: s.network, Setting: s.setting}
}

func (s seedSetting) problem() error {
	if err := wallet.CheckMnemonic(s.mnemonic); err != nil {
		return fmt.Errorf("%s %w; check the value in your secret manager and recreate the api with the new "+
			"environment", s.setting, err)
	}
	if err := wallet.CheckPassphrase(s.passphrase); err != nil {
		return fmt.Errorf("%s %w; check the value in your secret manager and recreate the api with the new "+
			"environment", s.passphraseSetting, err)
	}
	return nil
}

// A seed or passphrase that derives another root than the network's: named by its settings, never its words.
func (s seedSetting) custodyRoot(err error) error {
	if !errors.Is(err, walletmgr.ErrCustodyRootChanged) {
		return err
	}
	return fmt.Errorf("%w; restore the %s and %s that derive the stored root and recreate the api with the new "+
		"environment", err, s.setting, s.passphraseSetting)
}

// Every network refuses a public seed, and one standard wallets would not restore.
func (s seedSetting) refusal() error {
	if wallet.PublicMnemonic(s.mnemonic) {
		return fmt.Errorf("%s is a public test phrase; generate a fresh seed offline and recreate the api with the new "+
			"environment", s.setting)
	}
	return s.problem()
}
