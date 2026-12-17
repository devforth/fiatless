package wallet

import (
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/blockchains/bitcoin/address"
	"github.com/devforth/fiatless/application/backend/internal/models"
	keywallet "github.com/devforth/fiatless/application/backend/internal/wallet"

	"github.com/ethereum/go-ethereum/crypto"
)

// m/84'/0'/0'/0/37 of BIP-39's test phrase: a scalar with a leading zero byte, its address derived outside this code.
func TestAScalarWithALeadingZeroByteKeepsItsAddress(t *testing.T) {
	const mnemonic = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"
	key, err := keywallet.NewBIP84KeyGenerator(mnemonic, "").CreatePrivateKey(keywallet.BitcoinCoinType, 0, 0, 37)
	if err != nil {
		t.Fatal(err)
	}
	if crypto.FromECDSA(key)[0] != 0 {
		t.Fatal("index 37's scalar no longer starts with a zero byte, so this proves nothing")
	}
	const want = "bc1q5nlgay52lh6segw8cmsxu2x0kgfphf57a00fd9"
	if got := NewBitcoinWallet(key, models.BitcoinMainnet, address.P2WPKH).GetAddress().String(); got != want {
		t.Fatalf("m/84'/0'/0'/0/37 = %s, want %s", got, want)
	}
}
