package outbound

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/google/uuid"
)

func bip44Path(index uint32) string  { return fmt.Sprintf("m/44'/195'/0'/0/%d", index) }
func slip10Path(index uint32) string { return fmt.Sprintf("m/44'/501'/0'/0'/%d'", index) }

// A recorded path names its index only in the generator's own spelling of it.
func TestADepositKeysIndexIsTheOneItsPathSpells(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		path   string
		pathOf func(uint32) string
		index  uint32
		ok     bool
	}{
		{"m/44'/195'/0'/0/7", bip44Path, 7, true},
		{"m/44'/195'/0'/0/0", bip44Path, 0, true},
		{"m/44'/195'/0'/0/2147483647", bip44Path, 2147483647, true},
		{"m/44'/501'/0'/0'/7'", slip10Path, 7, true},
		{"m/44'/501'/0'/0/7", slip10Path, 0, false},
		{"m/44'/195'/0'/0'/7'", bip44Path, 0, false},
		{"m/44'/195'/0'/0/07", bip44Path, 0, false},
		{"m/44'/195'/0'/0/2147483648", bip44Path, 0, false},
		{"m/44'/60'/0'/0/7", bip44Path, 0, false},
		{"m/44'/195'/0'/0/+7", bip44Path, 0, false},
		{"m/44'/195'/0'/0/", bip44Path, 0, false},
		{"7", bip44Path, 0, false},
		{"", bip44Path, 0, false},
	} {
		index, ok := DepositKey{DerivationPath: test.path}.Index(test.pathOf)
		if ok != test.ok || (ok && index != test.index) {
			t.Errorf("Index(%q) = %d, %t; want %d, %t", test.path, index, ok, test.index, test.ok)
		}
	}
}

// The two names a signed intent may carry, spelled as the rows already hold them.
func TestASignerIsNamedByItsDepositWalletOrElseTheTreasuryBinding(t *testing.T) {
	t.Parallel()
	walletID := uuid.MustParse("11111111-2222-4333-8444-555555555555")
	blockchainID := uuid.MustParse("66666666-7777-4888-9999-aaaaaaaaaaaa")
	deposit := DepositKey{WalletID: walletID}.Reference()
	if deposit != "local-deposit-key-v1:11111111-2222-4333-8444-555555555555" {
		t.Fatalf("deposit key reference = %q", deposit)
	}
	treasury := "local-chain-signer-binding-v1:66666666-7777-4888-9999-aaaaaaaaaaaa"
	if got := TreasuryKeyReference(blockchainID); got != treasury {
		t.Fatalf("treasury key reference = %q", got)
	}
	if got := KeyReference(namedSigner{deposit}, blockchainID); got != deposit {
		t.Fatalf("a signer naming its key is recorded as %q, want %q", got, deposit)
	}
	if got := KeyReference(&namedSigner{deposit}, blockchainID); got != deposit {
		t.Fatalf("a pointer to a signer naming its key is recorded as %q, want %q", got, deposit)
	}
	if got := KeyReference(struct{}{}, blockchainID); got != treasury {
		t.Fatalf("a signer naming no key is recorded as %q, want the treasury binding", got)
	}
}

type namedSigner struct{ reference string }

func (signer namedSigner) KeyReference() string { return signer.reference }

func TestARedactedValueNeverPrintsWhatItHolds(t *testing.T) {
	t.Parallel()
	const secret = "a-mnemonic-that-must-not-print"
	holder := struct {
		Redacted
		Mnemonic string
	}{Mnemonic: secret}
	encoded, err := json.Marshal(holder)
	if err != nil {
		t.Fatal(err)
	}
	for name, rendered := range map[string]string{
		"%v": fmt.Sprintf("%v", holder), "%+v": fmt.Sprintf("%+v", holder), "%#v": fmt.Sprintf("%#v", holder),
		"%s": fmt.Sprintf("%s", &holder), "JSON": string(encoded),
	} {
		if rendered != "redacted" && rendered != `"redacted"` {
			t.Fatalf("%s printed %q", name, rendered)
		}
	}
}
