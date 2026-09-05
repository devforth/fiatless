package xrploutbound

import (
	"strings"
	"testing"

	"github.com/btcsuite/btcd/btcutil/v2/hdkeychain"
	"github.com/btcsuite/btcd/chaincfg/v2"

	xrplwallet "fiatless/pkg/blockchains/xrpl/wallet"
)

func deterministicSigner(t *testing.T, seedByte byte) *KeySigner {
	t.Helper()
	seed := make([]byte, 32)
	for index := range seed {
		seed[index] = seedByte
	}
	key, err := hdkeychain.NewMaster(seed, &chaincfg.MainNetParams)
	if err != nil {
		t.Fatalf("derive a master key: %v", err)
	}
	signer, err := NewKeySigner(xrplwallet.FromBip32Key(key))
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

// TestSignProducesABlobAndItsHash checks the pairing this lane depends on: the
// hash returned is the hash OF the blob returned, not of some other signing.
// Proved by construction — two payments that differ in any field must not share
// a hash, and re-signing the same payment must reproduce both exactly.
func TestSignProducesABlobAndItsHash(t *testing.T) {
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

	// Deterministic: XRPL signing is not randomised, so the same payment must
	// reproduce the same bytes. If it did not, the hash recorded in the intent
	// row could not identify the blob that was actually broadcast.
	againBlob, againHash, err := signer.Sign(payment(signer.Address(), destination, "1500000", 42))
	if err != nil {
		t.Fatalf("re-sign: %v", err)
	}
	if againBlob != blob || againHash != hash {
		t.Fatal("signing the same payment twice produced different bytes")
	}

	// And a different sequence is a different transaction. This is the property
	// migration 44 leans on: one live sequence per withdrawal means one possible
	// inclusion, so the hash is decisive.
	_, otherHash, err := signer.Sign(payment(signer.Address(), destination, "1500000", 43))
	if err != nil {
		t.Fatalf("sign with another sequence: %v", err)
	}
	if otherHash == hash {
		t.Fatal("two sequences produced one hash")
	}
}

// TestSignedHashIsBareUppercaseHex records rippled's convention at the boundary.
// Everything downstream stores hashes 0x-prefixed and lowercase — including this
// chain — so the normalisation has to happen, and it can only be written
// correctly if what arrives here is known.
func TestSignedHashIsBareUppercaseHex(t *testing.T) {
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
	if _, err := NewKeySigner(nil); err == nil {
		t.Fatal("a nil key was accepted")
	}
	signer := deterministicSigner(t, 3)
	if _, _, err := signer.Sign(nil); err == nil {
		t.Fatal("a nil payment was accepted")
	}
	if _, _, err := signer.Sign(map[string]any{"TransactionType": "Payment"}); err == nil {
		t.Fatal("a payment with no account was accepted")
	}
	// The SDK itself signs both of these; only this lane's own guard refuses them.
	stranger := deterministicSigner(t, 5)
	if _, _, err := signer.Sign(payment(stranger.Address(), signer.Address(), "1000", 1)); err == nil {
		t.Fatal("a payment from another account was accepted")
	}
}

func TestAddressIsAClassicRAddress(t *testing.T) {
	address := deterministicSigner(t, 3).Address()
	if !strings.HasPrefix(address, "r") || len(address) < 25 || len(address) > 35 {
		t.Fatalf("derived %q, which is not a classic r-address", address)
	}
}
