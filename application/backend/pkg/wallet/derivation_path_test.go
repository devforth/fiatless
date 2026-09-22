package wallet

import (
	"fmt"
	"math"
	"testing"

	"fiatless/pkg/utils"

	"github.com/tyler-smith/go-bip39"
)

// These spellings are already in immutable chain_signer_bindings rows; changing one changes which addresses we claim.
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
			// Solana hardens every segment, change and index included, as SLIP-10 ed25519 derives.
			name: "solana",
			path: func(i uint32) string {
				return NewSLIP10Ed25519KeyGenerator(mnemonic, passphrase).GetDerivationPath(utils.SolanaCoinType, 0, 0, i)
			},
			want: "m/44'/501'/0'/0'/%d'",
		},
	}

	// 1<<31 is the first hardened index: a notation switch there would mis-describe every wallet past it.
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

// Change an argument and both the path and the key must move; a segment honoured on one side only fails here.
func TestTheRecordedPathDescribesTheDerivedKey(t *testing.T) {
	const (
		mnemonic   = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"
		passphrase = ""
	)

	t.Run("bip44 change segment", func(t *testing.T) {
		generator := NewBIP44KeyGenerator(mnemonic, passphrase)
		firstPath := generator.GetDerivationPath(utils.EthereumCoinType, 0, 0, 7)
		secondPath := generator.GetDerivationPath(utils.EthereumCoinType, 0, 1, 7)
		if firstPath == secondPath {
			t.Fatalf("change 0 and change 1 share the path %q while deriving different keys",
				firstPath)
		}
		first, err := generator.CreatePrivateKey(utils.EthereumCoinType, 0, 0, 7)
		if err != nil {
			t.Fatalf("derive the change-0 key: %v", err)
		}
		second, err := generator.CreatePrivateKey(utils.EthereumCoinType, 0, 1, 7)
		if err != nil {
			t.Fatalf("derive the change-1 key: %v", err)
		}
		if first.D.Cmp(second.D) == 0 {
			t.Fatal("change 0 and change 1 derived the same key, so this test cannot " +
				"tell whether the path describes it")
		}
		if want := "m/44'/60'/0'/0/7"; firstPath != want {
			t.Fatalf("change-0 path = %q, want %q — every recorded EVM binding holds that string",
				firstPath, want)
		}
	})

	t.Run("ed25519 coin type", func(t *testing.T) {
		generator := NewSLIP10Ed25519KeyGenerator(mnemonic, passphrase)
		solana, err := generator.CreateEd25519PrivateKey(utils.SolanaCoinType, 0, 0, 3)
		if err != nil {
			t.Fatalf("derive the Solana key: %v", err)
		}
		other, err := generator.CreateEd25519PrivateKey(utils.XRPLCoinType, 0, 0, 3)
		if err != nil {
			t.Fatalf("derive the other-coin key: %v", err)
		}
		if solana.Equal(other) {
			t.Fatal("two coin types derived one key while their paths differ; the " +
				"recorded path would describe a key that was never derived")
		}
		seed := bip39.NewSeed(mnemonic, passphrase)
		master, err := utils.NewSlip10Master(seed)
		if err != nil {
			t.Fatalf("build the SLIP-10 master: %v", err)
		}
		node, err := master.DerivePath(
			utils.SolanaPurpose(), utils.SolanaCoinTypeHardened(),
			utils.SolanaAccount(0), utils.SolanaChange(0), utils.SolanaAddressIndex(3),
		)
		if err != nil {
			t.Fatalf("derive the reference key: %v", err)
		}
		if !solana.Equal(node.PrivateKeyEd25519()) {
			t.Fatal("the Solana key changed; every address this deployment owns is " +
				"derived from it")
		}
	})
}
