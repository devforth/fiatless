package wallet

import (
	"fmt"
	"math"
	"testing"

	"fiatless/pkg/utils"

	"github.com/tyler-smith/go-bip39"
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

// TestTheRecordedPathDescribesTheDerivedKey is the invariant behind the
// spellings above: GetDerivationPath is a description of what the generator
// actually derives, and the description is written into an immutable
// chain_signer_bindings row. Two segments used to be ignored on one side and
// honoured on the other — the BIP generator formatted /0/ for the change while
// deriving with the caller's, and the ed25519 generator formatted the caller's
// coin type while always deriving Solana's — so a caller straying from the
// zero-change, Solana-only path this deployment happens to use would have
// recorded a path for a key it never derived.
//
// The test says it structurally: change an argument, and BOTH the path and the
// key must move. A segment honoured on one side only fails here.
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
		// And the spelling every existing row holds is untouched.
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
		// Solana's own key is what it always was: the hardcoded segment this
		// replaced is HardenedIndex(SolanaCoinType) by definition.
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
