package solana

import (
	"testing"

	"github.com/devforth/fiatless/application/backend/pkg/blockchains/kernel"
	"github.com/devforth/fiatless/application/backend/pkg/wallet"
)

const testMnemonic = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"

func TestMainWalletDerivationGolden(t *testing.T) {
	gen := wallet.NewSLIP10Ed25519KeyGenerator(testMnemonic, "")
	m := NewWalletManager(gen, nil, kernel.SolanaMainnet)
	mw, err := m.GetMainWallet()
	if err != nil {
		t.Fatalf("GetMainWallet: %v", err)
	}
	const want = "B9sVeu4rJU12oUrUtzjc6BSNuEXdfvurZkdcaTVkP2LY"
	if got := mw.GetAddress().String(); got != want {
		t.Fatalf("main wallet address changed: got %s, want %s (key derivation must be preserved)", got, want)
	}
}
