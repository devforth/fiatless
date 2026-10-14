package chains

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
	"fiatless/internal/wallets/tron"
	"fiatless/pkg/utils"
	"fiatless/pkg/wallet"
)

// bind-treasury compares the operator's address with what the server would derive, so both must derive alike.
func TestTheTerminalDerivesTheTreasuryTheServerVerifies(t *testing.T) {
	ethereum := constants.GetEthereumBlockchainID(models.EthereumMainnet)
	bsc := constants.GetBSCBlockchainID(models.BSCMainnet)
	tronID := constants.GetTronBlockchainID(models.TronMainnet)
	t.Setenv("ETHEREUM_WALLET_MNEMONIC", mainnetTestMnemonic)
	t.Setenv("ETHEREUM_WALLET_PASSPHRASE", "the ethereum passphrase")
	t.Setenv("BSC_WALLET_MNEMONIC", mainnetTestMnemonic)
	t.Setenv("TRON_WALLET_MNEMONIC", mainnetTestMnemonic)
	derive := Treasuries(config.ModeMainnet)

	tronMain, err := tron.NewWalletManager(wallet.NewBIP44KeyGenerator(mainnetTestMnemonic, ""), nil, nil,
		models.TronMainnet).GetMainWallet()
	if err != nil {
		t.Fatal(err)
	}
	ethereumAddress, evmPath := deriveBuiltinBindingIdentity(t, ethereum, "the ethereum passphrase")
	bscAddress, _ := deriveBuiltinBindingIdentity(t, bsc, "")
	for network, want := range map[uuid.UUID]struct {
		binding  provisioning.SignerBinding
		settings string
	}{
		ethereum: {provisioning.SignerBinding{Profile: ethereumEnvSignerProfile, CoinType: utils.EthereumCoinType,
			MainAddress: ethereumAddress, MainDerivationPath: evmPath},
			"ETHEREUM_WALLET_MNEMONIC and ETHEREUM_WALLET_PASSPHRASE"},
		bsc: {provisioning.SignerBinding{Profile: bscEnvSignerProfile, CoinType: utils.EthereumCoinType,
			MainAddress: bscAddress, MainDerivationPath: evmPath}, "BSC_WALLET_MNEMONIC and BSC_WALLET_PASSPHRASE"},
		tronID: {provisioning.SignerBinding{Profile: localSignerProfile, CoinType: utils.TronCoinType,
			MainAddress: tronMain.GetAddress().String(), MainDerivationPath: "m/44'/195'/0'/0/0"},
			"TRON_WALLET_MNEMONIC and TRON_WALLET_PASSPHRASE"},
	} {
		got, settings, err := derive(context.Background(), network)
		if err != nil {
			t.Fatalf("derive %s: %v", network, err)
		}
		if got.Profile != want.binding.Profile || got.DerivationScheme != "bip44" ||
			got.CoinType != want.binding.CoinType || got.MainAddress != want.binding.MainAddress ||
			got.MainDerivationPath != want.binding.MainDerivationPath || settings != want.settings {
			t.Fatalf("network %s derives %+v from %q, want %+v from %q", network, got, settings, want.binding,
				want.settings)
		}
	}

	t.Setenv("BSC_WALLET_MNEMONIC", "")
	t.Setenv("TRON_WALLET_MNEMONIC",
		"abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about")
	for network, says := range map[uuid.UUID]string{
		bsc:    "BSC_WALLET_MNEMONIC is empty in this environment",
		tronID: "TRON_WALLET_MNEMONIC is a public test phrase",
		constants.GetBitcoinBlockchainID(models.BitcoinMainnet): "is not the Tron, Ethereum or BSC network",
	} {
		if _, _, err := derive(context.Background(), network); err == nil || !strings.Contains(err.Error(), says) {
			t.Fatalf("derive %s = %v, want a refusal saying %q", network, err, says)
		}
	}
}

// A hand-typed EVM address that fails EIP-55 is no other seed's treasury: the drift text's next step does not exist.
func TestABuiltinBindingThatFailsItsChecksumIsRefusedAsMistyped(t *testing.T) {
	ethereum := constants.GetEthereumBlockchainID(models.EthereumMainnet)
	address, path := deriveBuiltinBindingIdentity(t, ethereum, "")
	digit := byte('1')
	if address[2] == digit {
		digit = '2'
	}
	for mistake, stored := range map[string]string{
		"a digit changed": address[:2] + string(digit) + address[3:],
		"lower case":      strings.ToLower(address),
	} {
		t.Run(mistake, func(t *testing.T) {
			if provisioning.CheckEVMAddress(stored) == nil {
				t.Fatalf("%q passes EIP-55; the fixture no longer reproduces a typo", stored)
			}
			db := testutil.NewPostgresDB(t)
			seedBuiltinBindingNetworks(t, db)
			now := time.Now().UTC()
			if err := db.Create(&models.ChainSignerBinding{
				BlockchainID: ethereum, SignerProfile: ethereumEnvSignerProfile, DerivationScheme: "bip44",
				CoinType: int64(utils.EthereumCoinType), MainAddress: stored, MainDerivationPath: path,
				ActivatedAt: now, CreatedBy: "operator typed it", ChangeReason: "mainnet pilot treasury", CreatedAt: now,
			}).Error; err != nil {
				t.Fatalf("store the hand-typed binding: %v", err)
			}
			err := admitBuiltinEVMSignerBinding(context.Background(), db, config.ModeMainnet, ethereum,
				ethereumEnvSignerProfile, address, path)
			if !errors.Is(err, provisioning.ErrSignerAddressMistyped) {
				t.Fatalf("admission against %q = %v, want ErrSignerAddressMistyped", stored, err)
			}
			for _, want := range []string{stored, "fails its EIP-55 checksum", "no seed derives it",
				"recreate the launch database", "fiatless bind-treasury", "never edit the row"} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("refusal %q does not say %q", err, want)
				}
			}
			if strings.Contains(err.Error(), "seed and passphrase that derive it") {
				t.Fatalf("refusal %q sends the operator after a seed that does not exist", err)
			}
		})
	}
}
