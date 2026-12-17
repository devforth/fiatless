package evmoutbound

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"

	ethwallet "github.com/devforth/fiatless/application/backend/internal/blockchains/ethereum/utils/wallet"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	keywallet "github.com/devforth/fiatless/application/backend/internal/wallet"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
)

const depositKeysTestMnemonic = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"

type depositKeysFixture struct {
	keys    *DepositKeys
	manager *depositKeysManager
	key     outbound.DepositKey
	wallet  *ethwallet.EthereumWallet
}

// The key that legitimately derives index 17; each refusal below changes one thing about it.
func newDepositKeysFixture(t *testing.T) depositKeysFixture {
	t.Helper()
	generator := keywallet.NewBIP44KeyGenerator(depositKeysTestMnemonic, "")
	wallet := depositKeysDerivedWallet(t, generator, 17)
	manager := &depositKeysManager{blockchainID: uuid.New(), wallet: wallet}
	keys, err := NewDepositKeys(manager, generator, 60)
	if err != nil {
		t.Fatalf("NewDepositKeys() error = %v", err)
	}
	return depositKeysFixture{keys: keys, manager: manager, wallet: wallet, key: outbound.DepositKey{
		WalletID: uuid.New(), DerivationPath: "m/44'/60'/0'/0/17",
		Address: strings.ToLower(wallet.GetAddress().Hex()),
	}}
}

func TestADepositKeyResolvesTheWalletItsPathDerives(t *testing.T) {
	t.Parallel()
	f := newDepositKeysFixture(t)

	signer, err := f.keys.Signer(t.Context(), f.key)
	if err != nil {
		t.Fatalf("a matching deposit key was refused: %v", err)
	}
	if *signer.GetAddress() != *f.wallet.GetAddress() {
		t.Fatalf("signer address = %s, want %s", signer.GetAddress().Hex(), f.wallet.GetAddress().Hex())
	}
	// The manager stores EIP-55 spellings; the recorded address is lowercase.
	if f.manager.walletLookup != f.wallet.GetAddress().Hex() || f.manager.walletLookup == f.key.Address {
		t.Fatalf("GetWallet() lookup = %q, recorded = %q", f.manager.walletLookup, f.key.Address)
	}
	if signer.KeyReference() != f.key.Reference() ||
		outbound.KeyReference(signer, f.keys.BlockchainID()) != f.key.Reference() {
		t.Fatalf("the signer names %q, want %q", signer.KeyReference(), f.key.Reference())
	}
}

func TestADepositKeyThatDerivesAnotherAddressIsRefused(t *testing.T) {
	t.Parallel()
	for name, mutate := range map[string]func(*depositKeysFixture){
		"a path naming another index": func(f *depositKeysFixture) { f.key.DerivationPath = "m/44'/60'/0'/0/18" },
		"another key's address": func(f *depositKeysFixture) {
			f.key.Address = strings.ToLower(depositKeysWallet(t, strings.Repeat("5", 64)).GetAddress().Hex())
		},
		"another mnemonic": func(f *depositKeysFixture) {
			f.keys.keyGenerator = keywallet.NewBIP44KeyGenerator(
				"legal winner thank year wave sausage worth useful legal winner thank yellow", "")
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newDepositKeysFixture(t)
			mutate(&f)
			if _, err := f.keys.Signer(t.Context(), f.key); !errors.Is(err, outbound.ErrDepositKeyMismatch) {
				t.Fatalf("Signer() error = %v, want ErrDepositKeyMismatch", err)
			}
		})
	}
}

func TestADepositKeyIsRefusedUnlessTheWalletManagerHoldsIt(t *testing.T) {
	t.Parallel()
	const managerSecret = "manager-provider-secret"
	for name, manager := range map[string]depositKeysManager{
		"a manager error":      {getWalletErr: errors.New(managerSecret)},
		"no wallet":            {},
		"no private key":       {wallet: ethwallet.NewEthereumWallet(nil)},
		"another wallet's key": {wallet: depositKeysWallet(t, strings.Repeat("5", 64))},
	} {
		t.Run(name, func(t *testing.T) {
			f := newDepositKeysFixture(t)
			f.manager.wallet, f.manager.getWalletErr = manager.wallet, manager.getWalletErr
			_, err := f.keys.Signer(t.Context(), f.key)
			if !errors.Is(err, outbound.ErrDepositKeyMismatch) || strings.Contains(err.Error(), managerSecret) {
				t.Fatalf("Signer() error = %v", err)
			}
			if f.manager.walletCalls != 1 {
				t.Fatalf("GetWallet() calls = %d, want 1", f.manager.walletCalls)
			}
		})
	}
}

// Refused before the manager is asked: nothing about the key can be right.
func TestAMalformedDepositKeyIsRefusedUnread(t *testing.T) {
	t.Parallel()
	for name, mutate := range map[string]func(*depositKeysFixture){
		"no wallet":                 func(f *depositKeysFixture) { f.key.WalletID = uuid.Nil },
		"an EIP-55 address":         func(f *depositKeysFixture) { f.key.Address = f.wallet.GetAddress().Hex() },
		"the zero address":          func(f *depositKeysFixture) { f.key.Address = "0x0000000000000000000000000000000000000000" },
		"a malformed address":       func(f *depositKeysFixture) { f.key.Address = "0x1234" },
		"another coin's path":       func(f *depositKeysFixture) { f.key.DerivationPath = "m/44'/61'/0'/0/17" },
		"a hardened index":          func(f *depositKeysFixture) { f.key.DerivationPath = "m/44'/60'/0'/0/2147483648" },
		"a zero-padded index":       func(f *depositKeysFixture) { f.key.DerivationPath = "m/44'/60'/0'/0/017" },
		"a BIP-84 path":             func(f *depositKeysFixture) { f.key.DerivationPath = "m/84'/60'/0'/0/17" },
		"no path":                   func(f *depositKeysFixture) { f.key.DerivationPath = "" },
		"a drifted manager network": func(f *depositKeysFixture) { f.manager.blockchainID = uuid.New() },
	} {
		t.Run(name, func(t *testing.T) {
			f := newDepositKeysFixture(t)
			mutate(&f)
			if _, err := f.keys.Signer(t.Context(), f.key); !errors.Is(err, outbound.ErrDepositKeyMismatch) {
				t.Fatalf("Signer() error = %v, want ErrDepositKeyMismatch", err)
			}
			if f.manager.walletCalls != 0 {
				t.Fatalf("GetWallet() calls = %d, want 0", f.manager.walletCalls)
			}
		})
	}
	f := newDepositKeysFixture(t)
	var noContext context.Context
	if _, err := f.keys.Signer(noContext, f.key); !errors.Is(err, outbound.ErrDepositKeyMismatch) {
		t.Fatalf("Signer(nil) error = %v", err)
	}
}

func TestADerivationErrorIsRefusedWithoutItsDetail(t *testing.T) {
	t.Parallel()
	const secret = "derivation-secret-should-not-escape"
	f := newDepositKeysFixture(t)
	f.keys.keyGenerator = keywallet.NewBIP44KeyGenerator(secret, "")
	_, err := f.keys.Signer(t.Context(), f.key)
	if !errors.Is(err, outbound.ErrDepositKeyMismatch) || strings.Contains(err.Error(), secret) {
		t.Fatalf("Signer() error = %v", err)
	}
}

func TestADepositKeyKeepsItsContextsEnd(t *testing.T) {
	t.Parallel()
	t.Run("before the lookup", func(t *testing.T) {
		f := newDepositKeysFixture(t)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := f.keys.Signer(ctx, f.key); !errors.Is(err, context.Canceled) || f.manager.walletCalls != 0 {
			t.Fatalf("Signer() error/calls = %v/%d", err, f.manager.walletCalls)
		}
	})
	t.Run("during the lookup", func(t *testing.T) {
		f := newDepositKeysFixture(t)
		ctx, cancel := context.WithCancel(t.Context())
		f.manager.onWalletLookup = cancel
		if _, err := f.keys.Signer(ctx, f.key); !errors.Is(err, context.Canceled) || f.manager.walletCalls != 1 {
			t.Fatalf("Signer() error/calls = %v/%d", err, f.manager.walletCalls)
		}
	})
}

func TestDepositKeysNeverPrintTheirKeys(t *testing.T) {
	t.Parallel()
	f := newDepositKeysFixture(t)
	f.manager.formatSecret = "resolver-manager-secret-should-not-escape"
	signer, err := f.keys.Signer(t.Context(), f.key)
	if err != nil {
		t.Fatal(err)
	}
	privateKey := fmt.Sprintf("%x", crypto.FromECDSA(f.wallet.PrivateKey))
	for _, value := range []any{f.keys, *f.keys, signer, &signer} {
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		for name, rendered := range map[string]string{
			"%v": fmt.Sprintf("%v", value), "%+v": fmt.Sprintf("%+v", value),
			"%#v": fmt.Sprintf("%#v", value), "JSON": string(encoded),
		} {
			// JSON spells an exported *ecdsa.PrivateKey's scalar in decimal, never in hex.
			for _, secret := range []string{
				f.manager.formatSecret, depositKeysTestMnemonic, privateKey,
				new(big.Int).SetBytes(crypto.FromECDSA(f.wallet.PrivateKey)).String(),
			} {
				if strings.Contains(rendered, secret) {
					t.Fatalf("%s of %T printed key material: %s", name, value, rendered)
				}
			}
		}
	}
}

func TestNewDepositKeysRefusesAnIncompleteConfiguration(t *testing.T) {
	t.Parallel()
	generator := keywallet.NewBIP44KeyGenerator(depositKeysTestMnemonic, "")
	manager := &depositKeysManager{blockchainID: uuid.New()}
	var typedNilManager *depositKeysManager
	var typedNilGenerator *keywallet.BIPKeyGenerator
	for name, build := range map[string]func() (*DepositKeys, error){
		"no manager":      func() (*DepositKeys, error) { return NewDepositKeys(nil, generator, 60) },
		"a typed nil":     func() (*DepositKeys, error) { return NewDepositKeys(typedNilManager, generator, 60) },
		"no network":      func() (*DepositKeys, error) { return NewDepositKeys(&depositKeysManager{}, generator, 60) },
		"no generator":    func() (*DepositKeys, error) { return NewDepositKeys(manager, typedNilGenerator, 60) },
		"a hardened coin": func() (*DepositKeys, error) { return NewDepositKeys(manager, generator, firstHardenedBIP32Index) },
		"a BIP-84 account": func() (*DepositKeys, error) {
			return NewDepositKeys(manager, keywallet.NewBIP84KeyGenerator(depositKeysTestMnemonic, ""), 60)
		},
	} {
		if keys, err := build(); err == nil || keys != nil {
			t.Fatalf("%s was accepted", name)
		}
	}
}

type depositKeysManager struct {
	blockchainID   uuid.UUID
	wallet         *ethwallet.EthereumWallet
	getWalletErr   error
	onWalletLookup func()
	formatSecret   string
	walletLookup   string
	walletCalls    int
}

func (manager *depositKeysManager) String() string { return manager.formatSecret }

func (manager *depositKeysManager) GetWallet(address string) (*ethwallet.EthereumWallet, error) {
	manager.walletLookup = address
	manager.walletCalls++
	if manager.onWalletLookup != nil {
		manager.onWalletLookup()
	}
	return manager.wallet, manager.getWalletErr
}

func (manager *depositKeysManager) GetBlockchainID() uuid.UUID { return manager.blockchainID }

func (*depositKeysManager) GetMainWallet() (*ethwallet.EthereumWallet, error) {
	panic("unexpected GetMainWallet call")
}

func depositKeysWallet(t *testing.T, privateKeyHex string) *ethwallet.EthereumWallet {
	t.Helper()
	privateKey, err := crypto.HexToECDSA(privateKeyHex)
	if err != nil {
		t.Fatalf("decode private key fixture: %v", err)
	}
	return ethwallet.NewEthereumWallet(privateKey)
}

func depositKeysDerivedWallet(t *testing.T, generator *keywallet.BIPKeyGenerator, index uint32) *ethwallet.EthereumWallet {
	t.Helper()
	privateKey, err := generator.CreatePrivateKey(60, 0, 0, index)
	if err != nil {
		t.Fatalf("derive wallet fixture: %v", err)
	}
	return ethwallet.NewEthereumWallet(privateKey)
}
