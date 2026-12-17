package solanaoutbound

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	solanawallet "github.com/devforth/fiatless/application/backend/internal/blockchains/solana/wallet"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	keywallet "github.com/devforth/fiatless/application/backend/internal/wallet"

	"github.com/google/uuid"
)

const depositKeysTestMnemonic = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"

// The key at index 7, at the SLIP-10 path and address the wallet manager records for it.
func solanaDepositKey(t *testing.T, generator *keywallet.SLIP10Ed25519KeyGenerator) outbound.DepositKey {
	t.Helper()
	private, err := generator.CreateEd25519PrivateKey(501, 0, 0, 7)
	if err != nil {
		t.Fatal(err)
	}
	return outbound.DepositKey{
		WalletID: uuid.New(), DerivationPath: generator.GetDerivationPath(501, 0, 0, 7),
		Address: solanawallet.NewSolanaWallet(&private).GetAddress().String(),
	}
}

func TestASolanaDepositKeyResolvesTheWalletItsPathDerives(t *testing.T) {
	t.Parallel()
	generator := keywallet.NewSLIP10Ed25519KeyGenerator(depositKeysTestMnemonic, "")
	keys, err := NewDepositKeys(generator)
	if err != nil {
		t.Fatal(err)
	}
	key := solanaDepositKey(t, generator)
	if key.DerivationPath != "m/44'/501'/0'/0'/7'" {
		t.Fatalf("the wallet manager records %q", key.DerivationPath)
	}
	signer, err := keys.Signer(t.Context(), key)
	if err != nil {
		t.Fatalf("a matching deposit key was refused: %v", err)
	}
	if signer.Address() != key.Address || signer.KeyReference() != key.Reference() {
		t.Fatalf("signer = %s named %q, want %s named %q",
			signer.Address(), signer.KeyReference(), key.Address, key.Reference())
	}
	var _ SweepSigner = signer
}

func TestASolanaDepositKeyThatDerivesAnotherAddressIsRefused(t *testing.T) {
	t.Parallel()
	generator := keywallet.NewSLIP10Ed25519KeyGenerator(depositKeysTestMnemonic, "")
	keys, err := NewDepositKeys(generator)
	if err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*outbound.DepositKey){
		"another account's address": func(key *outbound.DepositKey) {
			key.Address = "So11111111111111111111111111111111111111112"
		},
		"a path naming another index": func(key *outbound.DepositKey) { key.DerivationPath = "m/44'/501'/0'/0'/8'" },
		"an unhardened BIP-44 path":   func(key *outbound.DepositKey) { key.DerivationPath = "m/44'/501'/0'/0/7" },
		"a case-folded address":       func(key *outbound.DepositKey) { key.Address = strings.ToLower(key.Address) },
		"no path":                     func(key *outbound.DepositKey) { key.DerivationPath = "" },
		"no wallet":                   func(key *outbound.DepositKey) { key.WalletID = uuid.Nil },
	} {
		key := solanaDepositKey(t, generator)
		mutate(&key)
		if _, err := keys.Signer(t.Context(), key); !errors.Is(err, outbound.ErrDepositKeyMismatch) {
			t.Fatalf("%s: Signer() error = %v, want ErrDepositKeyMismatch", name, err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := keys.Signer(ctx, solanaDepositKey(t, generator)); !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled context: Signer() error = %v", err)
	}
	if keys, err := NewDepositKeys(nil); err == nil || keys != nil {
		t.Fatal("deposit keys without a key generator were accepted")
	}
}

func TestSolanaDepositKeysNeverPrintTheirKeys(t *testing.T) {
	t.Parallel()
	generator := keywallet.NewSLIP10Ed25519KeyGenerator(depositKeysTestMnemonic, "")
	keys, err := NewDepositKeys(generator)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := keys.Signer(t.Context(), solanaDepositKey(t, generator))
	if err != nil {
		t.Fatal(err)
	}
	private, err := generator.CreateEd25519PrivateKey(501, 0, 0, 7)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []any{keys, *keys, signer, &signer} {
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		for _, rendered := range []string{
			fmt.Sprintf("%v", value), fmt.Sprintf("%+v", value), fmt.Sprintf("%#v", value), string(encoded),
		} {
			if strings.Contains(rendered, depositKeysTestMnemonic) || strings.Contains(rendered, fmt.Sprintf("%x", private.Seed())) ||
				strings.Contains(rendered, fmt.Sprintf("%v", []byte(private))) {
				t.Fatalf("%T printed key material: %s", value, rendered)
			}
		}
	}
}
