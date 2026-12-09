package bitcoin

import (
	"testing"

	"github.com/devforth/fiatless/application/backend/pkg/blockchains/bitcoin/address"
	"github.com/devforth/fiatless/application/backend/pkg/blockchains/kernel"
	"github.com/devforth/fiatless/application/backend/pkg/wallet"
)

const testMnemonic = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"

func TestMainWalletDerivationGolden(t *testing.T) {
	gen := wallet.NewBIP86KeyGenerator(testMnemonic, "")
	m := NewWalletManager(gen, nil, kernel.BitcoinMainnet, address.P2TR)
	mw, err := m.GetMainWallet()
	if err != nil {
		t.Fatalf("GetMainWallet: %v", err)
	}
	// BIP-86's own test vector: the first receiving address, m/86'/0'/0'/0/0 (bitcoin/bips, bip-0086.mediawiki).
	const want = "bc1p5cyxnuxmeuwuvkwfem96lqzszd02n6xdcjrs20cac6yqjjwudpxqkedrcr"
	if got := mw.GetAddress().String(); got != want {
		t.Fatalf("main wallet address changed: got %s, want %s (key derivation must be preserved)", got, want)
	}
}
