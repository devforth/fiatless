package bitcoin

import (
	"testing"

	"fiatless/pkg/blockchains/bitcoin/address"
	"fiatless/pkg/blockchains/kernel"
	"fiatless/pkg/wallet"
)

// testMnemonic is a well-known BIP-39 test vector (valid checksum). Never a real key.
const testMnemonic = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"

// TestMainWalletDerivationGolden pins the derived main-wallet (index 0) address so
// the migration to the generic core is proven to preserve key derivation. P2TR =>
// BIP-86 generator, matching the app default.
func TestMainWalletDerivationGolden(t *testing.T) {
	gen := wallet.NewBIP86KeyGenerator(testMnemonic, "")
	m := NewWalletManager(gen, nil, nil, kernel.BitcoinMainnet, address.P2TR)
	mw, err := m.GetMainWallet()
	if err != nil {
		t.Fatalf("GetMainWallet: %v", err)
	}
	const want = "bc1p5cyxnuxmeuwuvkwfem96lqzszd02n6xdcjrs20cac6yqjjwudpxqkedrcr"
	if got := mw.GetAddress().String(); got != want {
		t.Fatalf("main wallet address changed: got %s, want %s (key derivation must be preserved)", got, want)
	}
}
