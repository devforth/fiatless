package chains

import (
	"context"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/sethvargo/go-envconfig"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	evm_wallet "fiatless/internal/wallets/evm"
	"fiatless/internal/wallets/tron"
	"fiatless/pkg/utils"
	"fiatless/pkg/wallet"
)

// For bind-treasury: the binding a server in this mode verifies at startup, derived from the same environment and
// named by the settings it read. Nothing is dialled or written.
func Treasuries(mode config.Mode) func(context.Context, uuid.UUID) (provisioning.SignerBinding, string, error) {
	return func(ctx context.Context, blockchainID uuid.UUID) (provisioning.SignerBinding, string, error) {
		for _, chain := range []Chain{&evmChain{}, &tronChain{}} {
			if err := chain.ApplyProcessMode(mode); err != nil {
				return provisioning.SignerBinding{}, "", err
			}
			if !slices.Contains(chain.BlockchainIDs(), blockchainID) {
				continue
			}
			if err := envconfig.Process(ctx, chain.Config()); err != nil {
				return provisioning.SignerBinding{}, "", fmt.Errorf("read %s configuration: %w", chain.Name(), err)
			}
			if c, ok := chain.(*tronChain); ok {
				return c.derivedTreasury()
			}
			return chain.(*evmChain).derivedTreasury(blockchainID)
		}
		return provisioning.SignerBinding{}, "", fmt.Errorf("network %s is not the Tron, Ethereum or BSC network "+
			"of a %s process, the treasuries bind-treasury binds; bind another as "+
			"docs/runbooks/signer-binding-provisioning.md describes", blockchainID, mode)
	}
}

func (c *evmChain) derivedTreasury(blockchainID uuid.UUID) (provisioning.SignerBinding, string, error) {
	seed, profile := c.ethereumSeed(), ethereumEnvSignerProfile
	if blockchainID == constants.GetBSCBlockchainID(c.bscNetwork()) {
		seed, profile = c.bscSeed(), bscEnvSignerProfile
	}
	if err := seed.derivable(c.cfg.Mode); err != nil {
		return provisioning.SignerBinding{}, "", err
	}
	generator := wallet.NewBIP44KeyGenerator(seed.mnemonic, seed.passphrase)
	main, err := evm_wallet.NewWalletManager(generator, nil, nil, blockchainID, utils.EthereumCoinType).GetMainWallet()
	if err != nil {
		return provisioning.SignerBinding{}, "", fmt.Errorf("derive the %s treasury from %s: %w",
			seed.network, seed.setting, err)
	}
	return provisioning.SignerBinding{
		Profile: profile, DerivationScheme: "bip44", CoinType: utils.EthereumCoinType,
		MainAddress:        main.GetAddress().String(),
		MainDerivationPath: generator.GetDerivationPath(utils.EthereumCoinType, 0, 0, 0),
	}, seed.setting + " and " + seed.passphraseSetting, nil
}

// The server's own binding, from a manager built as Init builds it.
func (c *tronChain) derivedTreasury() (provisioning.SignerBinding, string, error) {
	seed := c.seed()
	if err := seed.derivable(c.cfg.Mode); err != nil {
		return provisioning.SignerBinding{}, "", err
	}
	c.manager = tron.NewWalletManager(wallet.NewBIP44KeyGenerator(c.cfg.Mnemonic, c.cfg.Passphrase), nil, nil, c.network())
	binding, err := c.signerBinding()
	if err != nil {
		return provisioning.SignerBinding{}, "", err
	}
	return *binding, seed.setting + " and " + seed.passphraseSetting, nil
}

// The server's own seed refusal, and an empty setting named as such.
func (s seedSetting) derivable(mode config.Mode) error {
	if s.mnemonic == "" {
		return fmt.Errorf("%s is empty in this environment, so the api derives no %s treasury: render the reviewed "+
			"seed into the api's environment, recreate the api with up -d and run this again", s.setting, s.network)
	}
	return s.refusal(mode)
}
