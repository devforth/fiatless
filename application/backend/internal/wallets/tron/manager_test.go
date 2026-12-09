package tron

import (
	"testing"

	"github.com/devforth/fiatless/application/backend/pkg/blockchains/kernel"
	"github.com/devforth/fiatless/application/backend/pkg/wallet"
)

const testMnemonic = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"

func TestMainWalletDerivationGolden(t *testing.T) {
	gen := wallet.NewBIP44KeyGenerator(testMnemonic, "")
	m := NewWalletManager(gen, nil, kernel.TronMainnet)
	mw, err := m.GetMainWallet()
	if err != nil {
		t.Fatalf("GetMainWallet: %v", err)
	}
	const want = "TUEZSdKsoDHQMeZwihtdoBiN46zxhGWYdH"
	if got := mw.GetAddress().String(); got != want {
		t.Fatalf("main wallet address changed: got %s, want %s (key derivation must be preserved)", got, want)
	}
}
