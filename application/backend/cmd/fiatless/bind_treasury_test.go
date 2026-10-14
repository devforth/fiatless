package main

import (
	"context"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/tyler-smith/go-bip39"

	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"
	evm_wallet "fiatless/internal/wallets/evm"
	"fiatless/pkg/utils"
	"fiatless/pkg/wallet"
)

// The binary hands bind-treasury the seed its environment holds; without that wiring it would bind nothing.
func TestTheBinaryBindsTheTreasuryItsSeedDerives(t *testing.T) {
	admin := testutil.NewPostgresDB(t)
	if err := constants.InitDatabaseData(context.Background(), repositories.NewRepositories(admin)); err != nil {
		t.Fatalf("seed the network catalog: %v", err)
	}
	entropy, _ := hex.DecodeString("0c1e24e5917779d297e14d45f14e1a1a")
	seed, err := bip39.NewMnemonic(entropy)
	if err != nil {
		t.Fatal(err)
	}
	sepolia := constants.GetEthereumBlockchainID(models.EthereumTestnetSepolia)
	derived, err := evm_wallet.NewWalletManager(wallet.NewBIP44KeyGenerator(seed, ""), nil, nil, sepolia,
		utils.EthereumCoinType).GetMainWallet()
	if err != nil {
		t.Fatal(err)
	}
	treasury := derived.GetAddress().String()

	output, err := runFiatless(t, []string{runtimeDSN(t, admin), "MODE=testnet", "API_AUTH_KEYS_JSON=" + apiKeys(),
		"ETHEREUM_WALLET_MNEMONIC=" + seed}, "", "bind-treasury", "-chain", sepolia.String(), "-address", treasury,
		"-operator", "alice", "-reason", "sepolia treasury")
	if err != nil || !strings.Contains(output, "bound the Ethereum (SEPOLIA) treasury to "+treasury) {
		t.Fatalf("bind-treasury exited %v:\n%s", err, output)
	}
	var bound string
	if err := admin.Raw(`SELECT main_address FROM chain_signer_bindings WHERE blockchain_id = ?`, sepolia).
		Row().Scan(&bound); err != nil || bound != treasury {
		t.Fatalf("the stored treasury is %q (%v), want %q", bound, err, treasury)
	}
}
