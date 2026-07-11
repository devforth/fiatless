package evm

import (
	"testing"

	"fiatless/pkg/utils"
	"fiatless/pkg/wallet"

	"github.com/google/uuid"
)

// testMnemonic is a well-known BIP-39 test vector (valid checksum). Never a real key.
const testMnemonic = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"

// TestMainWalletDerivationGolden pins the derived main-wallet (index 0) address so
// the migration to the generic core is proven to preserve key derivation.
// GetMainWallet only derives from the key, so the DB/registry arg can be nil.
func TestMainWalletDerivationGolden(t *testing.T) {
	gen := wallet.NewBIP44KeyGenerator(testMnemonic, "")
	m := NewWalletManager(gen, nil, nil, uuid.Nil, utils.EthereumCoinType)
	mw, err := m.GetMainWallet()
	if err != nil {
		t.Fatalf("GetMainWallet: %v", err)
	}
	const want = "0x9858EfFD232B4033E47d90003D41EC34EcaEda94"
	if got := mw.GetAddress().String(); got != want {
		t.Fatalf("main wallet address changed: got %s, want %s (key derivation must be preserved)", got, want)
	}
}
