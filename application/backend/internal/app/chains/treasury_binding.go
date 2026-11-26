package chains

import (
	"context"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/chainsync/evm/runtimeconfig"
	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	evm_wallet "fiatless/internal/wallets/evm"
	"fiatless/internal/wallets/solana"
	"fiatless/internal/wallets/tron"
	"fiatless/internal/wallets/xrpl"
	"fiatless/internal/withdrawaldestination"
	"fiatless/pkg/utils"
	"fiatless/pkg/wallet"
)

// For bind-treasury: the binding a server in this mode writes at its first start and verifies at every later one,
// derived from the same environment and named by the settings it read; a console-added network's from its row and
// signer profile. Nothing is dialled or written.
func Treasuries(cfg *config.Config, db *gorm.DB) func(context.Context, uuid.UUID) (provisioning.DerivedTreasury, error) {
	return func(ctx context.Context, blockchainID uuid.UUID) (provisioning.DerivedTreasury, error) {
		for _, chain := range All() {
			if err := chain.ApplyProcessMode(cfg.Mode); err != nil {
				return provisioning.DerivedTreasury{}, err
			}
			if !slices.Contains(chain.BlockchainIDs(), blockchainID) {
				continue
			}
			if err := config.ReadSettings(ctx, chain.Config()); err != nil {
				return provisioning.DerivedTreasury{}, fmt.Errorf("read %s configuration: %w", chain.Name(), err)
			}
			return chain.(treasuryDeriver).derivedTreasury(blockchainID)
		}
		return dynamicTreasury(ctx, db, cfg, blockchainID)
	}
}

type treasuryDeriver interface {
	derivedTreasury(blockchainID uuid.UUID) (provisioning.DerivedTreasury, error)
}

func (c *evmChain) derivedTreasury(blockchainID uuid.UUID) (provisioning.DerivedTreasury, error) {
	seed, profile := c.ethereumSeed(), ethereumEnvSignerProfile
	if blockchainID == constants.GetBSCBlockchainID(c.bscNetwork()) {
		seed, profile = c.bscSeed(), bscEnvSignerProfile
	}
	return evmTreasury(seed, c.cfg.Mode, blockchainID, profile, utils.EthereumCoinType)
}

// A console-added network as composition resolves it: its active row's metadata and the profile catalog.
func dynamicTreasury(
	ctx context.Context, db *gorm.DB, cfg *config.Config, blockchainID uuid.UUID,
) (provisioning.DerivedTreasury, error) {
	chain := &evmChain{}
	if err := chain.ApplyProcessMode(cfg.Mode); err != nil {
		return provisioning.DerivedTreasury{}, err
	}
	rows, err := repositories.NewSQLBlockchainRepository(db).GetActiveBlockchains(ctx,
		&models.Blockchain{ID: blockchainID, Network: "EVM"})
	if err != nil {
		return provisioning.DerivedTreasury{}, fmt.Errorf("read network %s: %w", blockchainID, err)
	}
	if blockchainID == uuid.Nil || len(rows) != 1 {
		return provisioning.DerivedTreasury{}, fmt.Errorf("network %s is no network a %s process binds: bind-treasury "+
			"binds Ethereum, BSC, Tron, Bitcoin, Solana, XRPL and the active networks added from the console",
			blockchainID, cfg.Mode)
	}
	catalog := cfg.DynamicEVM
	profiles, err := runtimeconfig.ParseDynamicProfileCatalog(catalog.SignerProfilesJSON, catalog.NodeProfilesJSON,
		catalog.IndexerProfilesJSON, catalog.AllowPrivateEndpoints)
	var spec dynamicEVMRuntime
	if err == nil {
		spec, err = chain.decodeDynamicEVMSpec(rows[0], profiles)
	}
	if err != nil {
		return provisioning.DerivedTreasury{}, fmt.Errorf("network %s does not compose in this process, so no seed "+
			"here derives its treasury; run bind-treasury with the api's environment: %w", blockchainID, err)
	}
	return evmTreasury(seedSetting{
		network: fmt.Sprintf("eip155:%d", spec.chainID), setting: spec.signer.mnemonicEnv,
		passphraseSetting: spec.signer.passphraseEnv, mnemonic: spec.signer.mnemonic,
		passphrase: spec.signer.passphrase,
	}, cfg.Mode, blockchainID, spec.signer.id, spec.slip44)
}

// As addBuiltinEVM and admitDynamic derive it: BIP-44 index 0 under the network's coin type.
func evmTreasury(
	seed seedSetting, mode config.Mode, blockchainID uuid.UUID, profile string, coinType uint32,
) (provisioning.DerivedTreasury, error) {
	if err := seed.derivable(mode); err != nil {
		return provisioning.DerivedTreasury{}, err
	}
	generator := wallet.NewBIP44KeyGenerator(seed.mnemonic, seed.passphrase)
	main, err := evm_wallet.NewWalletManager(generator, nil, blockchainID, coinType).GetMainWallet()
	if err != nil {
		return provisioning.DerivedTreasury{}, fmt.Errorf("derive the %s treasury from %s: %w", seed.network,
			seed.setting, err)
	}
	return provisioning.DerivedTreasury{Binding: provisioning.SignerBinding{
		Profile: profile, DerivationScheme: "bip44", CoinType: coinType,
		MainAddress:        main.GetAddress().String(),
		MainDerivationPath: generator.GetDerivationPath(coinType, 0, 0, 0),
	}, Settings: seed.settings(), Check: provisioning.CheckEVMAddress}, nil
}

// The server's own binding, from a manager built as Init builds it.
func (c *tronChain) derivedTreasury(uuid.UUID) (provisioning.DerivedTreasury, error) {
	return familyTreasury(c.seed(), c.cfg.Mode, provisioning.CheckTronAddress,
		func() (*provisioning.SignerBinding, error) {
			c.manager = tron.NewWalletManager(wallet.NewBIP44KeyGenerator(c.cfg.Mnemonic, c.cfg.Passphrase), nil,
				c.network())
			return c.signerBinding()
		})
}

func (c *bitcoinChain) derivedTreasury(uuid.UUID) (provisioning.DerivedTreasury, error) {
	return familyTreasury(c.seed(), c.cfg.Mode, addressRule("bitcoin", models.BlockchainNetwork(c.network())),
		func() (*provisioning.SignerBinding, error) {
			if err := c.newManager(nil); err != nil {
				return nil, err
			}
			return c.signerBinding()
		})
}

func (c *solanaChain) derivedTreasury(uuid.UUID) (provisioning.DerivedTreasury, error) {
	return familyTreasury(c.seed(), c.cfg.Mode, addressRule("solana", models.BlockchainNetwork(c.network())),
		func() (*provisioning.SignerBinding, error) {
			c.manager = solana.NewWalletManager(
				wallet.NewSLIP10Ed25519KeyGenerator(c.cfg.Mnemonic, c.cfg.Passphrase), nil, c.network())
			return c.signerBinding()
		})
}

func (c *xrplChain) derivedTreasury(uuid.UUID) (provisioning.DerivedTreasury, error) {
	return familyTreasury(c.seed(), c.cfg.Mode, addressRule("xrpl", models.BlockchainNetwork(c.network())),
		func() (*provisioning.SignerBinding, error) {
			c.manager = xrpl.NewWalletManager(wallet.NewBIP44KeyGenerator(c.cfg.Mnemonic, c.cfg.Passphrase), nil,
				c.network())
			return c.signerBinding()
		})
}

func familyTreasury(
	seed seedSetting, mode config.Mode, check func(string) error, binding func() (*provisioning.SignerBinding, error),
) (provisioning.DerivedTreasury, error) {
	if err := seed.derivable(mode); err != nil {
		return provisioning.DerivedTreasury{}, err
	}
	derived, err := binding()
	if err != nil {
		return provisioning.DerivedTreasury{}, err
	}
	return provisioning.DerivedTreasury{Binding: *derived, Settings: seed.settings(), Check: check}, nil
}

// The family's payout rule for an address, spelled exactly: a copy that fails it is a typo, not another seed.
func addressRule(chainCode string, network models.BlockchainNetwork) func(string) error {
	return func(address string) error {
		valid, err := withdrawaldestination.Validate(withdrawaldestination.Config{
			ChainCode: chainCode, Network: network, AssetStandard: models.AssetStandardNative,
			DestinationType: models.WithdrawalDestinationAddress, Address: address,
		})
		if err == nil && valid.CanonicalAddress != address {
			err = fmt.Errorf("written %q", valid.CanonicalAddress)
		}
		if err != nil {
			return fmt.Errorf("%q fails its checksum or is not a %s %s address (%v)", address, chainCode, network, err)
		}
		return nil
	}
}

// The server's own seed refusal, and an empty setting named as such.
func (s seedSetting) derivable(mode config.Mode) error {
	if s.mnemonic == "" {
		return fmt.Errorf("%s is empty in this environment, so the api derives no %s treasury: render the reviewed "+
			"seed into the api's environment, recreate the api with up -d --force-recreate api and run this again",
			s.setting, s.network)
	}
	return s.refusal(mode)
}

func (s seedSetting) settings() string {
	if s.passphraseSetting == "" {
		return s.setting
	}
	return s.setting + " and " + s.passphraseSetting
}

// Every halt the composed networks hold, read on each call: the banner, the re-bind door and the alert follow it.
func CollectTreasuryHalts(enabled []Chain) []provisioning.TreasuryHalt {
	var halts []provisioning.TreasuryHalt
	for _, chain := range enabled {
		if reporter, ok := chain.(TreasuryHaltReporter); ok {
			halts = append(halts, reporter.TreasuryHalts()...)
		}
	}
	return halts
}
