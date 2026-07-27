package tronoutbound

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
)

const persistedWireTestDestination = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"

// persistedWireFixture signs a real transaction and returns the evidence a
// durable row would hold about it.
func persistedWireFixture(
	t *testing.T, contract *string, feeLimitSun int64,
) (PersistedSignedTransactionEvidence, string) {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatalf("generate a key: %v", err)
	}
	signer, err := NewKeySigner(key)
	if err != nil {
		t.Fatalf("build a signer: %v", err)
	}
	timestamp := time.Now().UTC().Truncate(time.Millisecond)
	signed, err := BuildSignedTransaction(signer, Request{
		RefBlockNumber: 9_876_543,
		RefBlockID:     make([]byte, 32),
		Timestamp:      timestamp,
		Expiration:     timestamp.Add(30 * time.Minute),
		FeeLimitSun:    feeLimitSun,
		From:           signer.Address(),
		To:             persistedWireTestDestination,
		Contract:       contract,
		AmountSun:      big.NewInt(1_500_000),
	})
	if err != nil {
		t.Fatalf("build a signed transaction: %v", err)
	}
	return PersistedSignedTransactionEvidence{
		WireBytes:        signed.WireBytes(),
		TxHash:           signed.TxHash(),
		SHA256:           signed.SHA256(),
		ProtocolIdentity: signed.ProtocolIdentity(),
	}, signer.Address()
}

// TestPersistedNativeTransactionRoundTrips is the core proof: everything the
// verifier re-derives from the bytes must equal what the builder produced.
//
// If this passes, a replay can hand back persisted evidence knowing the bytes
// really are the transaction the identity describes — which is the whole reason
// the replay path is allowed to exist instead of signing again.
func TestPersistedNativeTransactionRoundTrips(t *testing.T) {
	evidence, source := persistedWireFixture(t, nil, 0)

	verified, err := VerifyPersistedSignedTransaction(evidence, source, 9_876_543)
	if err != nil {
		t.Fatalf("a freshly signed transaction failed verification: %v", err)
	}
	if verified.TxHash() != evidence.TxHash {
		t.Fatalf("hash = %q, want %q", verified.TxHash(), evidence.TxHash)
	}
	if verified.SHA256() != evidence.SHA256 {
		t.Fatal("the digest changed through verification")
	}
	parameters := verified.Parameters()
	if parameters.SourceAddress != source {
		t.Fatalf("source = %q, want %q", parameters.SourceAddress, source)
	}
	if parameters.DestinationAddress != persistedWireTestDestination {
		t.Fatalf("destination = %q, want %q",
			parameters.DestinationAddress, persistedWireTestDestination)
	}
	if parameters.AmountSun != "1500000" {
		t.Fatalf("amount = %q, want 1500000", parameters.AmountSun)
	}
	if parameters.ContractAddress != nil {
		t.Fatal("a native transfer decoded with a contract address")
	}
	if parameters.FeeLimitSun != 0 {
		t.Fatalf("fee limit = %d, want 0 on a native transfer", parameters.FeeLimitSun)
	}
	// The reference block must survive: it is the fork binding, and a transfer
	// verified against the wrong fork could be replayed on another chain.
	if len(parameters.RefBlockBytes) != 2 || len(parameters.RefBlockHash) != 8 {
		t.Fatalf("reference block decoded as %d/%d bytes, want 2/8",
			len(parameters.RefBlockBytes), len(parameters.RefBlockHash))
	}
	if parameters.Expiration.Sub(parameters.TransactionTimestamp) != 30*time.Minute {
		t.Fatalf("expiration window decoded as %s",
			parameters.Expiration.Sub(parameters.TransactionTimestamp))
	}
}

// TestPersistedTRC20TransactionRoundTrips covers the contract-call shape,
// including the ABI word the encoder is easiest to get wrong.
func TestPersistedTRC20TransactionRoundTrips(t *testing.T) {
	contract := persistedWireTestDestination
	evidence, source := persistedWireFixture(t, &contract, 15_000_000)

	verified, err := VerifyPersistedSignedTransaction(evidence, source, 9_876_543)
	if err != nil {
		t.Fatalf("a TRC-20 transfer failed verification: %v", err)
	}
	parameters := verified.Parameters()
	if parameters.ContractAddress == nil || *parameters.ContractAddress != contract {
		t.Fatalf("contract = %v, want %q", parameters.ContractAddress, contract)
	}
	// The recipient must come back from the ABI word with its 0x41 prefix restored.
	// Reading the word as a complete address would yield a different, well-formed
	// address — the encoder's 21-vs-20 byte trap in reverse.
	if parameters.DestinationAddress != persistedWireTestDestination {
		t.Fatalf("TRC-20 recipient decoded as %q, want %q",
			parameters.DestinationAddress, persistedWireTestDestination)
	}
	if parameters.AmountSun != "1500000" {
		t.Fatalf("TRC-20 amount decoded as %q", parameters.AmountSun)
	}
	if parameters.FeeLimitSun != 15_000_000 {
		t.Fatalf("fee limit = %d, want 15000000", parameters.FeeLimitSun)
	}
}

// TestPersistedVerificationRefusesEveryCorruption is the point of the verifier.
//
// Each case is a row that could exist after corruption, a partial write, or an
// earlier buggy version — and each would otherwise be replayed as if it were the
// transaction the plan authorised.
func TestPersistedVerificationRefusesEveryCorruption(t *testing.T) {
	base, source := persistedWireFixture(t, nil, 0)

	for name, corrupt := range map[string]func(*PersistedSignedTransactionEvidence){
		"a flipped byte in the bytes": func(e *PersistedSignedTransactionEvidence) {
			e.WireBytes[len(e.WireBytes)/2] ^= 0xff
		},
		"empty bytes": func(e *PersistedSignedTransactionEvidence) {
			e.WireBytes = nil
		},
		"a digest for other bytes": func(e *PersistedSignedTransactionEvidence) {
			e.SHA256 = sha256.Sum256([]byte("something else"))
		},
		"a hash for another transaction": func(e *PersistedSignedTransactionEvidence) {
			other := sha256.Sum256([]byte("another body"))
			e.TxHash = "0x" + hex.EncodeToString(other[:])
		},
		"an uppercase hash": func(e *PersistedSignedTransactionEvidence) {
			e.TxHash = "0X" + e.TxHash[2:]
		},
		"a truncated hash": func(e *PersistedSignedTransactionEvidence) {
			e.TxHash = e.TxHash[:64]
		},
		"an identity claiming another recipient": func(e *PersistedSignedTransactionEvidence) {
			e.ProtocolIdentity["to"] = "TXYZopYRdj2D9XRtbG411XZZ3kM5VkAeBf"
		},
		"an identity claiming another amount": func(e *PersistedSignedTransactionEvidence) {
			e.ProtocolIdentity["amount_atomic"] = "999"
		},
		"an identity claiming a contract": func(e *PersistedSignedTransactionEvidence) {
			e.ProtocolIdentity["asset_contract"] = persistedWireTestDestination
		},
		"an identity missing a key": func(e *PersistedSignedTransactionEvidence) {
			delete(e.ProtocolIdentity, "expiration_ms")
		},
		"an identity with an extra key": func(e *PersistedSignedTransactionEvidence) {
			e.ProtocolIdentity["surprise"] = "value"
		},
	} {
		evidence, _ := persistedWireFixture(t, nil, 0)
		corrupt(&evidence)
		if _, err := VerifyPersistedSignedTransaction(evidence, source, 9_876_543); err == nil {
			t.Fatalf("%s was accepted", name)
		} else if !errors.Is(err, ErrPersistedTransactionEvidence) {
			t.Fatalf("%s gave %v, want ErrPersistedTransactionEvidence", name, err)
		}
	}

	// A different expected source: the signature recovers to the real signer, so
	// claiming another wallet signed must be refused. This is the check that makes
	// "these bytes spend from this wallet" a proof.
	if _, err := VerifyPersistedSignedTransaction(
		base, persistedWireTestDestination, 9_876_543,
	); !errors.Is(err, ErrPersistedTransactionEvidence) {
		t.Fatalf("a foreign expected source gave %v", err)
	}
	// A malformed expected source.
	for _, address := range []string{"", "0xab", "not-an-address"} {
		if _, err := VerifyPersistedSignedTransaction(base, address, 9_876_543); err == nil {
			t.Fatalf("expected source %q was accepted", address)
		}
	}
}

// TestIdentityComparisonSurvivesJSONRoundTripping is a bug this verifier would
// otherwise have on every single replay.
//
// The persisted identity has been through JSONB, so its numbers come back as
// float64 while the freshly derived ones are int64. Comparing the maps with == or
// reflect.DeepEqual would report EVERY replay as corrupt — a verifier that always
// says no is as useless as one that always says yes.
func TestIdentityComparisonSurvivesJSONRoundTripping(t *testing.T) {
	derived := map[string]any{
		"ref_block_number": int64(9876543),
		"expiration_ms":    int64(1753553000000),
		"amount_atomic":    "1500000",
		"asset_contract":   "",
	}
	// What JSON gives back: every number a float64.
	persisted := map[string]any{
		"ref_block_number": float64(9876543),
		"expiration_ms":    float64(1753553000000),
		"amount_atomic":    "1500000",
		"asset_contract":   "",
	}
	if !sameTronProtocolIdentity(derived, persisted) {
		t.Fatal("a JSON-round-tripped identity compared unequal to its own values")
	}
	// A genuinely different number must still be caught, including one that only
	// differs beyond float64's exact-integer comfort zone for small values.
	persisted["expiration_ms"] = float64(1753553000001)
	if sameTronProtocolIdentity(derived, persisted) {
		t.Fatal("a differing expiration compared equal")
	}
}
