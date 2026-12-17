package xrploutbound

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	fiatlessxrplwallet "github.com/devforth/fiatless/application/backend/internal/blockchains/xrpl/wallet"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	keywallet "github.com/devforth/fiatless/application/backend/internal/wallet"

	"github.com/google/uuid"
)

const depositKeysTestMnemonic = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"

// The key at index 7, its address as the wallet manager derives and records it.
func xrplDepositKey(t *testing.T, generator *keywallet.BIPKeyGenerator) outbound.DepositKey {
	t.Helper()
	bip32Key, err := generator.CreateBIP32Key(144, 0, 0, 7)
	if err != nil {
		t.Fatal(err)
	}
	return outbound.DepositKey{
		WalletID: uuid.New(), DerivationPath: generator.GetDerivationPath(144, 0, 0, 7),
		Address: fiatlessxrplwallet.NewXRPLWallet(bip32Key).GetAddress().String(),
	}
}

func TestAnXRPLDepositKeyResolvesTheWalletItsPathDerives(t *testing.T) {
	t.Parallel()
	generator := keywallet.NewBIP44KeyGenerator(depositKeysTestMnemonic, "")
	keys, err := NewDepositKeys(generator)
	if err != nil {
		t.Fatal(err)
	}
	key := xrplDepositKey(t, generator)
	signer, err := keys.Signer(t.Context(), key)
	if err != nil {
		t.Fatalf("a matching deposit key was refused: %v", err)
	}
	if signer.Address() != key.Address || signer.KeyReference() != key.Reference() {
		t.Fatalf("signer = %s named %q, want %s named %q",
			signer.Address(), signer.KeyReference(), key.Address, key.Reference())
	}
}

func TestAnXRPLDepositKeyThatDerivesAnotherAddressIsRefused(t *testing.T) {
	t.Parallel()
	generator := keywallet.NewBIP44KeyGenerator(depositKeysTestMnemonic, "")
	keys, err := NewDepositKeys(generator)
	if err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*outbound.DepositKey){
		"another account's address":   func(key *outbound.DepositKey) { key.Address = treasuryAddress },
		"a path naming another index": func(key *outbound.DepositKey) { key.DerivationPath = "m/44'/144'/0'/0/8" },
		"the Tron coin's path":        func(key *outbound.DepositKey) { key.DerivationPath = "m/44'/195'/0'/0/7" },
		"a case-folded address":       func(key *outbound.DepositKey) { key.Address = strings.ToLower(key.Address) },
		"no path":                     func(key *outbound.DepositKey) { key.DerivationPath = "" },
		"no wallet":                   func(key *outbound.DepositKey) { key.WalletID = uuid.Nil },
	} {
		key := xrplDepositKey(t, generator)
		mutate(&key)
		if _, err := keys.Signer(t.Context(), key); !errors.Is(err, outbound.ErrDepositKeyMismatch) {
			t.Fatalf("%s: Signer() error = %v, want ErrDepositKeyMismatch", name, err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := keys.Signer(ctx, xrplDepositKey(t, generator)); !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled context: Signer() error = %v", err)
	}
	if keys, err := NewDepositKeys(nil); err == nil || keys != nil {
		t.Fatal("deposit keys without a key generator were accepted")
	}
}

func TestXRPLDepositKeysNeverPrintTheirKeys(t *testing.T) {
	t.Parallel()
	generator := keywallet.NewBIP44KeyGenerator(depositKeysTestMnemonic, "")
	keys, err := NewDepositKeys(generator)
	if err != nil {
		t.Fatal(err)
	}
	key := xrplDepositKey(t, generator)
	signer, err := keys.Signer(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	bip32Key, err := generator.CreateBIP32Key(144, 0, 0, 7)
	if err != nil {
		t.Fatal(err)
	}
	privateKey := fiatlessxrplwallet.FromBip32Key(bip32Key).PrivateKey
	for _, value := range []any{keys, *keys, signer, &signer} {
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		for _, rendered := range []string{
			fmt.Sprintf("%v", value), fmt.Sprintf("%+v", value), fmt.Sprintf("%#v", value), string(encoded),
		} {
			if strings.Contains(rendered, depositKeysTestMnemonic) || strings.Contains(rendered, privateKey) {
				t.Fatalf("%T printed key material: %s", value, rendered)
			}
		}
	}
}
