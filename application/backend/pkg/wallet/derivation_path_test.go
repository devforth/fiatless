package wallet

import (
	"fmt"
	"math"
	"testing"

	"fiatless/pkg/utils"
)

// TestGetDerivationPathSpelling pins the exact path string every chain records.
//
// The path a wallet manager reports is written into a chain_signer_bindings
// row, and that row is immutable: a change to any spelling below changes which
// addresses this deployment claims to own, and no migration undoes it. So these
// are not preferences — they are what has already been written.
//
// The Tron manager used to hand-write "m/44'/195'/0'/0/%d" as a format string
// instead of asking its generator, the way its Solana sibling warns against.
// This test is what proved the hand-written string and the generator agreed
// before the copy was removed; it now keeps the generator from drifting away
// from what the rows already hold.
func TestGetDerivationPathSpelling(t *testing.T) {
	const (
		mnemonic   = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"
		passphrase = ""
	)

	tests := []struct {
		name string
		path func(index uint32) string
		want string // one %d, the address index
	}{
		{
			name: "tron",
			path: func(i uint32) string {
				return NewBIP44KeyGenerator(mnemonic, passphrase).GetDerivationPath(utils.TronCoinType, 0, 0, i)
			},
			want: "m/44'/195'/0'/0/%d",
		},
		{
			name: "evm",
			path: func(i uint32) string {
				return NewBIP44KeyGenerator(mnemonic, passphrase).GetDerivationPath(utils.EthereumCoinType, 0, 0, i)
			},
			want: "m/44'/60'/0'/0/%d",
		},
		{
			name: "xrpl",
			path: func(i uint32) string {
				return NewBIP44KeyGenerator(mnemonic, passphrase).GetDerivationPath(utils.XRPLCoinType, 0, 0, i)
			},
			want: "m/44'/144'/0'/0/%d",
		},
		{
			name: "bitcoin bip44",
			path: func(i uint32) string {
				return NewBIP44KeyGenerator(mnemonic, passphrase).GetDerivationPath(utils.BitcoinCoinType, 0, 0, i)
			},
			want: "m/44'/0'/0'/0/%d",
		},
		{
			name: "bitcoin bip49",
			path: func(i uint32) string {
				return NewBIP49KeyGenerator(mnemonic, passphrase).GetDerivationPath(utils.BitcoinCoinType, 0, 0, i)
			},
			want: "m/49'/0'/0'/0/%d",
		},
		{
			name: "bitcoin bip84",
			path: func(i uint32) string {
				return NewBIP84KeyGenerator(mnemonic, passphrase).GetDerivationPath(utils.BitcoinCoinType, 0, 0, i)
			},
			want: "m/84'/0'/0'/0/%d",
		},
		{
			name: "bitcoin bip86",
			path: func(i uint32) string {
				return NewBIP86KeyGenerator(mnemonic, passphrase).GetDerivationPath(utils.BitcoinCoinType, 0, 0, i)
			},
			want: "m/86'/0'/0'/0/%d",
		},
		{
			// Solana hardens every segment, change and index included; that is
			// what SLIP-10 ed25519 actually derives.
			name: "solana",
			path: func(i uint32) string {
				return NewSLIP10Ed25519KeyGenerator(mnemonic, passphrase).GetDerivationPath(utils.SolanaCoinType, 0, 0, i)
			},
			want: "m/44'/501'/0'/0'/%d'",
		},
	}

	// 1<<31 is the first hardened index: a path string that silently switched
	// notation there would mis-describe every wallet past two billion.
	indices := []uint32{0, 1, 2, 1 << 31, math.MaxUint32}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			for _, index := range indices {
				want := fmt.Sprintf(test.want, index)
				if got := test.path(index); got != want {
					t.Errorf("index %d: path = %q, want %q", index, got, want)
				}
			}
		})
	}
}
