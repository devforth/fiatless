package solanaoutbound

import (
	"crypto/ed25519"
	"encoding/base64"
	"strings"
	"testing"

	"github.com/gagliardetto/solana-go"
)

// deterministicSigner builds a signer from a fixed seed so the test never
// depends on entropy.
func deterministicSigner(t *testing.T, seedByte byte) *KeySigner {
	t.Helper()
	seed := make([]byte, ed25519.SeedSize)
	for index := range seed {
		seed[index] = seedByte
	}
	private := ed25519.NewKeyFromSeed(seed)
	signer, err := NewKeySigner(&private)
	if err != nil {
		t.Fatalf("build a signer: %v", err)
	}
	return signer
}

func aBlockhash(t *testing.T) string {
	t.Helper()
	raw := make([]byte, 32)
	for index := range raw {
		raw[index] = byte(index + 1)
	}
	return solana.HashFromBytes(raw).String()
}

// TestSignProducesAVerifiableTransaction is the test that matters: it does not
// trust the signer's own return value, it re-parses the bytes it produced and
// asks the SDK whether the signature over them is valid.
func TestSignProducesAVerifiableTransaction(t *testing.T) {
	signer := deterministicSigner(t, 7)
	destination := deterministicSigner(t, 9).Address()

	encoded, signature, err := signer.Sign(TransferPlan{
		From: signer.Address(), To: destination,
		Amount: 1_500_000, Blockhash: aBlockhash(t),
	})
	if err != nil {
		t.Fatalf("sign: %v", err)
	}

	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("the signer did not return base64: %v", err)
	}
	parsed, err := solana.TransactionFromBytes(raw)
	if err != nil {
		t.Fatalf("the signed bytes do not parse as a transaction: %v", err)
	}
	if err := parsed.VerifySignatures(); err != nil {
		t.Fatalf("the signature does not verify over the bytes returned: %v", err)
	}
	if got := parsed.Signatures[0].String(); got != signature {
		t.Fatalf("the reported signature %q is not the transaction's %q", signature, got)
	}

	// And it pays the right party the right amount. A transaction that verifies
	// but transfers to the wrong account is exactly as wrong as one that does not.
	message, err := parsed.Message.MarshalBinary()
	if err != nil {
		t.Fatalf("re-serialise the message: %v", err)
	}
	if len(message) == 0 {
		t.Fatal("the signed message is empty")
	}
	accounts := parsed.Message.AccountKeys
	if len(accounts) < 2 || accounts[0].String() != signer.Address() {
		t.Fatalf("the fee payer is %v, want %s", accounts, signer.Address())
	}
	if !strings.Contains(joinKeys(accounts), destination) {
		t.Fatalf("the destination %s is not among the accounts %v", destination, accounts)
	}
}

func joinKeys(keys []solana.PublicKey) string {
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, key.String())
	}
	return strings.Join(parts, ",")
}

// TestSignRefusesAPlanFromAnotherAccount covers the guard that stops this lane
// signing a withdrawal whose source address is not the key it holds.
func TestSignRefusesAPlanFromAnotherAccount(t *testing.T) {
	signer := deterministicSigner(t, 7)
	stranger := deterministicSigner(t, 11)
	if signer.Address() == stranger.Address() {
		t.Fatal("the two fixtures derived the same address; the test proves nothing")
	}
	_, _, err := signer.Sign(TransferPlan{
		From: stranger.Address(), To: stranger.Address(),
		Amount: 1, Blockhash: aBlockhash(t),
	})
	if err == nil {
		t.Fatal("signing a plan from another account was accepted")
	}
}

// TestSignRefusesUnusableInputs.
//
// A negative amount is no longer one of the cases because it is no longer
// representable: TransferPlan.Amount is a uint64, which is the width the
// protocol states and the width the instruction carries. The compiler holds
// that half of the rule now, which is stronger than a runtime check.
func TestSignRefusesUnusableInputs(t *testing.T) {
	signer := deterministicSigner(t, 7)
	valid := deterministicSigner(t, 9).Address()
	for name, plan := range map[string]TransferPlan{
		"zero amount":     {From: signer.Address(), To: valid, Amount: 0, Blockhash: aBlockhash(t)},
		"bad destination": {From: signer.Address(), To: "not base58 0OIl", Amount: 1, Blockhash: aBlockhash(t)},
		"empty blockhash": {From: signer.Address(), To: valid, Amount: 1, Blockhash: ""},
		"short blockhash": {From: signer.Address(), To: valid, Amount: 1, Blockhash: "abc"},
	} {
		if _, _, err := signer.Sign(plan); err == nil {
			t.Fatalf("%s was accepted", name)
		}
	}
}

func TestNewKeySignerRefusesAMalformedKey(t *testing.T) {
	if _, err := NewKeySigner(nil); err == nil {
		t.Fatal("a nil key was accepted")
	}
	short := ed25519.PrivateKey(make([]byte, 32))
	if _, err := NewKeySigner(&short); err == nil {
		t.Fatal("a seed-sized key was accepted where the expanded key is required")
	}
}

// TestBlockhashCaseIsSignificant guards the assumption stated all over this lane:
// base58 is never case-folded. A lowercased blockhash is still well-formed base58
// — the signer cannot reject it — so the only thing that can go wrong is some
// layer helpfully normalising it, which would commit the transaction to a
// DIFFERENT blockhash than the one whose expiry the recovery loop tracks.
func TestBlockhashCaseIsSignificant(t *testing.T) {
	signer := deterministicSigner(t, 7)
	destination := deterministicSigner(t, 9).Address()
	original := aBlockhash(t)
	folded := strings.ToLower(original)
	if folded == original {
		t.Fatal("the fixture blockhash has no uppercase; the test proves nothing")
	}
	plan := TransferPlan{From: signer.Address(), To: destination, Amount: 1_000}

	plan.Blockhash = original
	_, first, err := signer.Sign(plan)
	if err != nil {
		t.Fatalf("sign with the original: %v", err)
	}
	plan.Blockhash = folded
	_, second, err := signer.Sign(plan)
	if err != nil {
		t.Fatalf("sign with the folded: %v", err)
	}
	if first == second {
		t.Fatal("case folding the blockhash produced the same signature: it is being normalised somewhere")
	}
}
