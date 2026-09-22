package xrpl

import (
	"testing"

	"fiatless/pkg/blockchains/kernel"
	"fiatless/pkg/wallet"
)

const testMnemonic = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"

func TestMainWalletDerivationGolden(t *testing.T) {
	gen := wallet.NewBIP44KeyGenerator(testMnemonic, "")
	m := NewWalletManager(gen, nil, nil, kernel.XRPLMainnet)
	mw, err := m.GetMainWallet()
	if err != nil {
		t.Fatalf("GetMainWallet: %v", err)
	}
	const want = "rHsMGQEkVNJmpGWs8XUBoTBiAAbwxZN5v3"
	if got := mw.GetAddress().String(); got != want {
		t.Fatalf("main wallet address changed: got %s, want %s (key derivation must be preserved)", got, want)
	}
}
