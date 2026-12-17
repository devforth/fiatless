package tronoutbound

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"testing"

	tronwallet "github.com/devforth/fiatless/application/backend/internal/blockchains/tron/wallet"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	keywallet "github.com/devforth/fiatless/application/backend/internal/wallet"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
)

const depositKeysTestMnemonic = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"

// The key at index 7, its address as the wallet manager derives and records it.
func tronDepositKey(t *testing.T, generator *keywallet.BIPKeyGenerator) outbound.DepositKey {
	t.Helper()
	private, err := generator.CreatePrivateKey(195, 0, 0, 7)
	if err != nil {
		t.Fatal(err)
	}
	return outbound.DepositKey{
		WalletID: uuid.New(), DerivationPath: generator.GetDerivationPath(195, 0, 0, 7),
		Address: tronwallet.NewTronWallet(private).GetAddress().String(),
	}
}

func TestATronDepositKeyResolvesTheWalletItsPathDerives(t *testing.T) {
	t.Parallel()
	generator := keywallet.NewBIP44KeyGenerator(depositKeysTestMnemonic, "")
	keys, err := NewDepositKeys(generator)
	if err != nil {
		t.Fatal(err)
	}
	key := tronDepositKey(t, generator)
	signer, err := keys.Signer(t.Context(), key)
	if err != nil {
		t.Fatalf("a matching deposit key was refused: %v", err)
	}
	if signer.Address() != key.Address || signer.KeyReference() != key.Reference() {
		t.Fatalf("signer = %s named %q, want %s named %q",
			signer.Address(), signer.KeyReference(), key.Address, key.Reference())
	}
}

func TestATronDepositKeyThatDerivesAnotherAddressIsRefused(t *testing.T) {
	t.Parallel()
	generator := keywallet.NewBIP44KeyGenerator(depositKeysTestMnemonic, "")
	keys, err := NewDepositKeys(generator)
	if err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*outbound.DepositKey){
		"another account's address": func(key *outbound.DepositKey) { key.Address = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t" },
		"a path naming another index": func(key *outbound.DepositKey) {
			key.DerivationPath = "m/44'/195'/0'/0/8"
		},
		"a case-folded address": func(key *outbound.DepositKey) { key.Address = strings.ToLower(key.Address) },
		"the EVM coin's path":   func(key *outbound.DepositKey) { key.DerivationPath = "m/44'/60'/0'/0/7" },
		"a hardened path":       func(key *outbound.DepositKey) { key.DerivationPath = "m/44'/195'/0'/0'/7'" },
		"no path":               func(key *outbound.DepositKey) { key.DerivationPath = "" },
		"no wallet":             func(key *outbound.DepositKey) { key.WalletID = uuid.Nil },
	} {
		key := tronDepositKey(t, generator)
		mutate(&key)
		if _, err := keys.Signer(t.Context(), key); !errors.Is(err, outbound.ErrDepositKeyMismatch) {
			t.Fatalf("%s: Signer() error = %v, want ErrDepositKeyMismatch", name, err)
		}
	}
	other, err := NewDepositKeys(keywallet.NewBIP44KeyGenerator(
		"legal winner thank year wave sausage worth useful legal winner thank yellow", ""))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.Signer(t.Context(), tronDepositKey(t, generator)); !errors.Is(err, outbound.ErrDepositKeyMismatch) {
		t.Fatalf("another mnemonic's key: Signer() error = %v, want ErrDepositKeyMismatch", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := keys.Signer(ctx, tronDepositKey(t, generator)); !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled context: Signer() error = %v", err)
	}
	var noContext context.Context
	if _, err := keys.Signer(noContext, tronDepositKey(t, generator)); !errors.Is(err, outbound.ErrDepositKeyMismatch) {
		t.Fatalf("no context: Signer() error = %v", err)
	}
	if keys, err := NewDepositKeys(nil); err == nil || keys != nil {
		t.Fatal("deposit keys without a key generator were accepted")
	}
}

func TestTronDepositKeysNeverPrintTheirKeys(t *testing.T) {
	t.Parallel()
	generator := keywallet.NewBIP44KeyGenerator(depositKeysTestMnemonic, "")
	keys, err := NewDepositKeys(generator)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := keys.Signer(t.Context(), tronDepositKey(t, generator))
	if err != nil {
		t.Fatal(err)
	}
	private, err := generator.CreatePrivateKey(195, 0, 0, 7)
	if err != nil {
		t.Fatal(err)
	}
	// The scalar in decimal, as JSON spells it, and in hex with and without its leading zero bytes.
	scalar := crypto.FromECDSA(private)
	secrets := []string{depositKeysTestMnemonic, new(big.Int).SetBytes(scalar).String(),
		fmt.Sprintf("%x", new(big.Int).SetBytes(scalar).Bytes()), fmt.Sprintf("%x", scalar)}
	for _, value := range []any{keys, *keys, signer, &signer} {
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		for _, rendered := range []string{
			fmt.Sprintf("%v", value), fmt.Sprintf("%+v", value), fmt.Sprintf("%#v", value), string(encoded),
		} {
			if slices.ContainsFunc(secrets, func(secret string) bool { return strings.Contains(rendered, secret) }) {
				t.Fatalf("%T printed key material: %s", value, rendered)
			}
		}
	}
}
