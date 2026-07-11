package solana

import (
	"testing"

	"fiatless/pkg/blockchains/kernel"
	"fiatless/pkg/wallet"
)

// testMnemonic is a well-known BIP-39 test vector (valid checksum). Never a real key.
const testMnemonic = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"

// TestMainWalletDerivationGolden pins the derived main-wallet (index 0) address so
// the Phase 3 migration to the generic core is proven to preserve key derivation.
func TestMainWalletDerivationGolden(t *testing.T) {
	gen := wallet.NewSLIP10Ed25519KeyGenerator(testMnemonic, "")
	m := NewWalletManager(gen, nil, nil, kernel.SolanaMainnet)
	mw, err := m.GetMainWallet()
	if err != nil {
		t.Fatalf("GetMainWallet: %v", err)
	}
	const want = "B9sVeu4rJU12oUrUtzjc6BSNuEXdfvurZkdcaTVkP2LY"
	if got := mw.GetAddress().String(); got != want {
		t.Fatalf("main wallet address changed: got %s, want %s (key derivation must be preserved)", got, want)
	}
}
