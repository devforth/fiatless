package evmoutbound

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestVerifyPersistedSignedTransaction(t *testing.T) {
	t.Parallel()
	signer := testWallet(t, strings.Repeat("3", 64))
	request := validLegacyRequest()
	signed, err := BuildSignedTransaction(signer, request)
	if err != nil {
		t.Fatalf("build fixture: %v", err)
	}
	evidence := persistedEvidence(signed)
	expectedSource := strings.ToLower(signer.GetAddress().Hex())

	verified, err := VerifyPersistedSignedTransaction(evidence, expectedSource, request)
	if err != nil {
		t.Fatalf("VerifyPersistedSignedTransaction() error = %v", err)
	}
	if verified.TxHash() != signed.TxHash() || verified.SHA256() != signed.SHA256() ||
		verified.ProtocolIdentity() != signed.ProtocolIdentity() ||
		!bytes.Equal(verified.WireBytes(), signed.WireBytes()) {
		t.Fatal("verified evidence does not match the signed fixture")
	}

	evidence.WireBytes[0] ^= 0xff
	if bytes.Equal(evidence.WireBytes, verified.WireBytes()) {
		t.Fatal("mutating caller-owned evidence changed the verified transaction")
	}
	wire := verified.WireBytes()
	wire[0] ^= 0xff
	if bytes.Equal(wire, verified.WireBytes()) {
		t.Fatal("WireBytes did not return a defensive copy")
	}
}

func TestVerifyPersistedSignedTransactionAssetsAndFeeModes(t *testing.T) {
	t.Parallel()
	signer := testWallet(t, strings.Repeat("3", 64))
	expectedSource := strings.ToLower(signer.GetAddress().Hex())

	nativeDynamic := validLegacyRequest()
	nativeDynamic.ChainID.SetInt64(8453)
	nativeDynamic.LegacyFee = nil
	nativeDynamic.EIP1559Fee = validDynamicFee()

	tokenLegacy := validLegacyRequest()
	tokenLegacy.ChainID.SetInt64(56)
	tokenLegacy.AssetContract = stringPointer(testContract)
	tokenLegacy.GasLimit = 65_000

	tokenDynamic := validLegacyRequest()
	tokenDynamic.ChainID.SetInt64(137)
	tokenDynamic.AssetContract = stringPointer(testContract)
	tokenDynamic.GasLimit = 65_000
	tokenDynamic.LegacyFee = nil
	tokenDynamic.EIP1559Fee = validDynamicFee()

	for _, test := range []struct {
		name    string
		request Request
	}{
		{name: "native EIP-1559", request: nativeDynamic},
		{name: "ERC-20 legacy", request: tokenLegacy},
		{name: "ERC-20 EIP-1559", request: tokenDynamic},
	} {
		t.Run(test.name, func(t *testing.T) {
			signed, err := BuildSignedTransaction(signer, test.request)
			if err != nil {
				t.Fatalf("build fixture: %v", err)
			}
			verified, err := VerifyPersistedSignedTransaction(
				persistedEvidence(signed),
				expectedSource,
				test.request,
			)
			if err != nil {
				t.Fatalf("VerifyPersistedSignedTransaction() error = %v", err)
			}
			if verified.TxHash() != signed.TxHash() ||
				verified.SHA256() != signed.SHA256() ||
				verified.ProtocolIdentity() != signed.ProtocolIdentity() ||
				!bytes.Equal(verified.WireBytes(), signed.WireBytes()) {
				t.Fatal("verified evidence does not match the signed fixture")
			}
		})
	}
}

func TestVerifyPersistedSignedTransactionRejectsTampering(t *testing.T) {
	t.Parallel()
	signer := testWallet(t, strings.Repeat("3", 64))
	request := validLegacyRequest()
	signed, err := BuildSignedTransaction(signer, request)
	if err != nil {
		t.Fatalf("build fixture: %v", err)
	}
	expectedSource := strings.ToLower(signer.GetAddress().Hex())

	tests := []struct {
		name   string
		mutate func(*PersistedSignedTransactionEvidence, *string, *Request)
	}{
		{
			name: "wire bytes",
			mutate: func(e *PersistedSignedTransactionEvidence, _ *string, _ *Request) {
				e.WireBytes[len(e.WireBytes)-1] ^= 0x01
			},
		},
		{
			name: "transaction hash",
			mutate: func(e *PersistedSignedTransactionEvidence, _ *string, _ *Request) {
				e.TxHash = "0x" + strings.Repeat("0", 64)
			},
		},
		{
			name: "noncanonical transaction hash",
			mutate: func(e *PersistedSignedTransactionEvidence, _ *string, _ *Request) {
				e.TxHash = strings.ToUpper(e.TxHash)
			},
		},
		{
			name: "SHA-256",
			mutate: func(e *PersistedSignedTransactionEvidence, _ *string, _ *Request) {
				e.SHA256[0] ^= 0x01
			},
		},
		{
			name: "protocol identity",
			mutate: func(e *PersistedSignedTransactionEvidence, _ *string, _ *Request) {
				e.ProtocolIdentity.Nonce++
			},
		},
		{
			name: "expected source",
			mutate: func(_ *PersistedSignedTransactionEvidence, source *string, _ *Request) {
				*source = "0x0000000000000000000000000000000000000001"
			},
		},
		{
			name: "request",
			mutate: func(_ *PersistedSignedTransactionEvidence, _ *string, request *Request) {
				request.Nonce++
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			evidence := persistedEvidence(signed)
			source := expectedSource
			candidateRequest := request
			test.mutate(&evidence, &source, &candidateRequest)
			_, verifyErr := VerifyPersistedSignedTransaction(evidence, source, candidateRequest)
			if !errors.Is(verifyErr, ErrPersistedTransactionEvidence) ||
				verifyErr.Error() != ErrPersistedTransactionEvidence.Error() {
				t.Fatalf("VerifyPersistedSignedTransaction() error = %v", verifyErr)
			}
		})
	}
}

func TestVerifyPersistedSignedTransactionRejectsWireBounds(t *testing.T) {
	t.Parallel()
	signer := testWallet(t, strings.Repeat("3", 64))
	source := strings.ToLower(signer.GetAddress().Hex())
	request := validLegacyRequest()

	for _, test := range []struct {
		name string
		wire []byte
	}{
		{name: "empty", wire: nil},
		{
			name: "one byte above one MiB",
			wire: make([]byte, maxPersistedSignedTransactionWireBytes+1),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := VerifyPersistedSignedTransaction(
				PersistedSignedTransactionEvidence{WireBytes: test.wire},
				source,
				request,
			)
			if !errors.Is(err, ErrPersistedTransactionEvidence) ||
				err.Error() != ErrPersistedTransactionEvidence.Error() {
				t.Fatalf("VerifyPersistedSignedTransaction() error = %v", err)
			}
		})
	}
}

func TestPersistedSignedTransactionFormattingIsRedacted(t *testing.T) {
	t.Parallel()
	const marker = "prebroadcast-wire-must-not-escape"
	wire := []byte(marker)
	digest := sha256.Sum256(wire)
	transaction := SignedTransaction{
		wire: wire, txHash: marker, digest: digest,
		identity: ProtocolIdentity{From: marker},
	}
	evidence := PersistedSignedTransactionEvidence{
		WireBytes: wire, TxHash: marker, SHA256: digest,
		ProtocolIdentity: ProtocolIdentity{From: marker},
	}

	for name, value := range map[string]any{
		"signed transaction":             transaction,
		"signed transaction pointer":     &transaction,
		"persisted transaction evidence": evidence,
		"persisted evidence pointer":     &evidence,
	} {
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatalf("%s JSON error = %v", name, err)
		}
		outputs := []string{
			fmt.Sprintf("%v", value),
			fmt.Sprintf("%+v", value),
			fmt.Sprintf("%#v", value),
			string(encoded),
		}
		markers := []string{
			marker,
			fmt.Sprintf("%v", wire),
			fmt.Sprintf("%#v", wire),
			hex.EncodeToString(wire),
		}
		for _, output := range outputs {
			for _, secret := range markers {
				if strings.Contains(output, secret) {
					t.Fatalf("%s formatting leaked %q in %q", name, secret, output)
				}
			}
		}
	}
}

func persistedEvidence(signed SignedTransaction) PersistedSignedTransactionEvidence {
	return PersistedSignedTransactionEvidence{
		WireBytes:        signed.WireBytes(),
		TxHash:           signed.TxHash(),
		SHA256:           signed.SHA256(),
		ProtocolIdentity: signed.ProtocolIdentity(),
	}
}
