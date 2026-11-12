package chains

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/chainsync/evm/runtimeconfig"
	"fiatless/internal/config"
	"fiatless/internal/wallets/walletmgr"
	"fiatless/pkg/utils"
	"fiatless/pkg/wallet"
)

// Stored in chain_signer_bindings and compared at every startup: changing it is a custody change.
const localSignerProfile = "local"

// A network whose wallet seed phrase this process holds, the setting that supplied it, and why standard
// wallets would not restore its keys from it (nil when they would). Never any part of the seed.
type HeldSeed struct {
	Network, Setting string
	Problem          error
}

// One wallet seed setting and its passphrase; the values never leave this package.
type seedSetting struct {
	network, setting, passphraseSetting, mnemonic, passphrase string
	// Solana derives through SLIP-10, every other chain through BIP-32.
	slip10 bool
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
		mnemonic:          c.cfg.Mnemonic, passphrase: c.cfg.Passphrase, slip10: true}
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
	return HeldSeed{Network: s.network, Setting: s.setting, Problem: s.problem()}
}

func (s seedSetting) problem() error {
	if err := utils.CheckMnemonic(s.mnemonic); err != nil {
		return fmt.Errorf("%s %w; check the value in your secret manager and recreate the api with the new "+
			"environment", s.setting, err)
	}
	if err := utils.CheckPassphrase(s.passphrase); err != nil {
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

// Mainnet refuses a public seed or one standard wallets would not restore. Testnet refuses only what its
// derivation refuses anyway, so it derives what it did before; app.New warns about the rest.
func (s seedSetting) refusal(mode config.Mode) error {
	if mode == config.ModeMainnet && utils.PublicMnemonic(s.mnemonic) {
		return fmt.Errorf("%s is a public test phrase; generate a fresh seed offline and recreate the api with the new "+
			"environment", s.setting)
	}
	derivable := utils.DerivableMnemonic(s.mnemonic)
	if s.slip10 {
		derivable = wallet.SLIP10Derivable(s.mnemonic)
	}
	if mode != config.ModeMainnet && derivable {
		return nil
	}
	return s.problem()
}

func refuseUnpolicedSweepAssets(db *gorm.DB, blockchainID uuid.UUID, chain string) error {
	var unpoliced []struct {
		ID       uuid.UUID `gorm:"column:id"`
		AssetKey string    `gorm:"column:asset_key"`
		Mainnet  bool      `gorm:"column:mainnet"`
	}
	if err := db.Raw(`
		SELECT asset.id, asset.asset_key, blockchain.network = 'MAINNET' AS mainnet
		  FROM chain_assets AS asset
		  JOIN blockchains AS blockchain ON blockchain.id = asset.blockchain_id
		  JOIN chain_asset_states AS asset_state
		    ON asset_state.chain_asset_id = asset.id
		   AND asset_state.blockchain_id = asset.blockchain_id
		 WHERE asset.blockchain_id = ?
		   AND asset_state.state = 'active'
		   AND asset_state.sweep_enabled
		   AND NOT EXISTS (
		       SELECT 1 FROM chain_sweep_policies AS policy
		        WHERE policy.chain_asset_id = asset_state.chain_asset_id
		          AND policy.blockchain_id = asset_state.blockchain_id)
		 ORDER BY asset.asset_key
	`, blockchainID).Scan(&unpoliced).Error; err != nil {
		// /readyz shows this unauthenticated; the statement logger already logged err.
		return fmt.Errorf("the database did not answer which %s assets on %s carry the sweep capability with no "+
			"sweep policy; its error is in the api log as \"database statement failed\": fix the database, then "+
			"recreate the api", chain, blockchainID)
	}
	if len(unpoliced) == 0 {
		return nil
	}
	asset := unpoliced[0]
	// Mainnet mounts no console door; remove-sweep-policy needs a policy to remove.
	door := "Set a sweep policy for it, which gives the capability its threshold, then recreate the api"
	if !asset.Mainnet {
		door = "Enter a sweep policy for it from the operator console or with the command below, which gives the " +
			"capability its threshold, then recreate the api"
	}
	return fmt.Errorf(
		"asset %q (chain asset %s) on %s carries the sweep capability but has no sweep policy, so the "+
			"planner can never select it while the merchant API advertises consolidation for it. %s:\n"+
			"  fiatless set-sweep-policy -asset %s -minimum <amount> -retain 0 -operator <name> -reason <why>\n"+
			"To stop sweeping it instead, remove that policy afterwards:\n"+
			"  fiatless remove-sweep-policy -asset %s -operator <name> -reason <why>",
		asset.AssetKey, asset.ID, chain, door, asset.ID, asset.ID)
}
