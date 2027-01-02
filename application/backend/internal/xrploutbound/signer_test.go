package xrploutbound

import (
	"errors"
	"strings"
	"testing"

	xrpl_wallet "github.com/XRPLF/xrpl-go/xrpl/wallet"
	"github.com/btcsuite/btcd/btcutil/v2/hdkeychain"
	"github.com/btcsuite/btcd/chaincfg/v2"

	xrplwallet "github.com/devforth/fiatless/application/backend/internal/blockchains/xrpl/wallet"
)

func deterministicWallet(t *testing.T, seedByte byte) *xrpl_wallet.Wallet {
	t.Helper()
	seed := make([]byte, 32)
	for index := range seed {
		seed[index] = seedByte
	}
	key, err := hdkeychain.NewMaster(seed, &chaincfg.MainNetParams)
	if err != nil {
		t.Fatalf("derive a master key: %v", err)
	}
	return xrplwallet.FromBip32Key(key)
}

func deterministicSigner(t *testing.T, seedByte byte) *KeySigner {
	t.Helper()
	signer, err := NewKeySigner(deterministicWallet(t, seedByte))
	if err != nil {
		t.Fatalf("build a signer: %v", err)
	}
	return signer
}

func payment(from, to string, drops string, sequence uint32) map[string]any {
	return map[string]any{
		"TransactionType":    "Payment",
		"Account":            from,
		"Destination":        to,
		"Amount":             drops,
		"Fee":                "20",
		"Sequence":           sequence,
		"LastLedgerSequence": uint32(90_000_000),
	}
}

func TestSignProducesABlobAndItsHash(t *testing.T) {
	t.Parallel()
	signer := deterministicSigner(t, 3)
	destination := deterministicSigner(t, 5).Address()
	if signer.Address() == destination {
		t.Fatal("the two fixtures derived one address; the test proves nothing")
	}

	blob, hash, err := signer.Sign(payment(signer.Address(), destination, "1500000", 42))
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	if blob == "" || hash == "" {
		t.Fatal("signing returned an empty blob or hash")
	}

	// XRPL signing is deterministic: the same payment must reproduce the same bytes.
	againBlob, againHash, err := signer.Sign(payment(signer.Address(), destination, "1500000", 42))
	if err != nil {
		t.Fatalf("re-sign: %v", err)
	}
	if againBlob != blob || againHash != hash {
		t.Fatal("signing the same payment twice produced different bytes")
	}

	_, otherHash, err := signer.Sign(payment(signer.Address(), destination, "1500000", 43))
	if err != nil {
		t.Fatalf("sign with another sequence: %v", err)
	}
	if otherHash == hash {
		t.Fatal("two sequences produced one hash")
	}
}

func TestSignedHashIsBareUppercaseHex(t *testing.T) {
	t.Parallel()
	signer := deterministicSigner(t, 3)
	_, hash, err := signer.Sign(payment(
		signer.Address(), deterministicSigner(t, 5).Address(), "1000", 1))
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	if strings.HasPrefix(hash, "0x") || strings.HasPrefix(hash, "0X") {
		t.Fatalf("rippled returned a prefixed hash %q; the normalisation assumption is wrong", hash)
	}
	if len(hash) != 64 {
		t.Fatalf("hash %q is %d characters, want 64", hash, len(hash))
	}
	if hash != strings.ToUpper(hash) {
		t.Fatalf("hash %q is not uppercase; the normalisation assumption is wrong", hash)
	}
}

func TestSignerRefusesUnusableInput(t *testing.T) {
	t.Parallel()
	if _, err := NewKeySigner(nil); err == nil {
		t.Fatal("a nil key was accepted")
	}
	signer := deterministicSigner(t, 3)
	if _, _, err := signer.Sign(nil); !errors.Is(err, ErrInvalidSigner) {
		t.Fatal("a nil payment was accepted")
	}
	if _, _, err := signer.Sign(map[string]any{"TransactionType": "Payment"}); !errors.Is(err, ErrInvalidSigner) {
		t.Fatal("a payment with no account was accepted")
	}
	// The SDK refuses both too; ErrInvalidSigner is this lane's own guard.
	stranger := deterministicSigner(t, 5)
	if _, _, err := signer.Sign(payment(stranger.Address(), signer.Address(), "1000", 1)); !errors.Is(err, ErrInvalidSigner) {
		t.Fatal("a payment from another account was accepted")
	}
}

func TestAddressIsAClassicRAddress(t *testing.T) {
	t.Parallel()
	address := deterministicSigner(t, 3).Address()
	if !strings.HasPrefix(address, "r") || len(address) < 25 || len(address) > 35 {
		t.Fatalf("derived %q, which is not a classic r-address", address)
	}
}
