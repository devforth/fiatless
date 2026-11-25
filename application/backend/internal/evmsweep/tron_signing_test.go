package evmsweep

import (
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/tronoutbound"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
)

// buildRealTronTransaction uses tronoutbound's real builder; a fake would drift from what is under test.
func buildRealTronTransaction(
	t *testing.T, destination string, amountSun int64,
) (tronoutbound.SignedTransaction, *tronoutbound.KeySigner) {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatalf("generate a key: %v", err)
	}
	signer, err := tronoutbound.NewKeySigner(key)
	if err != nil {
		t.Fatalf("build a Tron signer: %v", err)
	}
	timestamp := time.Now().UTC().Truncate(time.Millisecond)
	signed, err := tronoutbound.BuildSignedTransaction(signer, tronoutbound.Request{
		RefBlockNumber: 1234,
		RefBlockID:     make([]byte, 32),
		Timestamp:      timestamp,
		Expiration:     timestamp.Add(30 * time.Minute),
		From:           signer.Address(),
		To:             destination,
		AmountSun:      big.NewInt(amountSun),
	})
	if err != nil {
		t.Fatalf("build a signed Tron transaction: %v", err)
	}
	return signed, signer
}

const tronSigningTestTreasury = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"

// tronoutbound signs from signer.Address(), not Request.From, so a wrong key moves another wallet's funds.
func TestTronSigningRefusesAForeignSigner(t *testing.T) {
	t.Parallel()
	signed, signer := buildRealTronTransaction(t, tronSigningTestTreasury, 1_000_000)
	input := TronSigningInput{
		Signed:       signed,
		KeyReference: "local://fiatless-test/tron/sweep",
		KeyVersion:   "version-1",
		ProviderID:   "trongrid",
	}

	own := preparationExecutionRow{
		BlockchainID:  uuid.New(),
		SourceAddress: signer.Address(),
	}
	if err := validTronSigningInput(input, own); err != nil {
		t.Fatalf("a correctly-signed transaction was refused: %v", err)
	}

	foreign := preparationExecutionRow{
		BlockchainID:  own.BlockchainID,
		SourceAddress: "TXYZopYRdj2D9XRtbG411XZZ3kM5VkAeBf",
	}
	err := validTronSigningInput(input, foreign)
	if err == nil {
		t.Fatal("a transaction signed by a foreign key was accepted")
	}
	if !errors.Is(err, ErrCustodyIdentity) {
		t.Fatalf("refused as %v, want ErrCustodyIdentity", err)
	}
}

// Each refusal happens before any statement runs, so the error names the missing value.
func TestTronSigningRefusesIncompleteEvidence(t *testing.T) {
	t.Parallel()
	signed, signer := buildRealTronTransaction(t, tronSigningTestTreasury, 1_000_000)
	execution := preparationExecutionRow{
		BlockchainID:  uuid.New(),
		SourceAddress: signer.Address(),
	}
	base := TronSigningInput{
		Signed:       signed,
		KeyReference: "local://fiatless-test/tron/sweep",
		KeyVersion:   "version-1",
		ProviderID:   "trongrid",
	}

	for _, test := range []struct {
		name   string
		mutate func(*TronSigningInput)
		want   string
	}{
		{
			name:   "no key reference",
			mutate: func(in *TronSigningInput) { in.KeyReference = "" },
			want:   "Tron sweep signing requires a key reference and version",
		},
		{
			name:   "no key version",
			mutate: func(in *TronSigningInput) { in.KeyVersion = "" },
			want:   "Tron sweep signing requires a key reference and version",
		},
		{
			name:   "no provider",
			mutate: func(in *TronSigningInput) { in.ProviderID = "" },
			want:   "Tron sweep signing requires a valid provider id",
		},
		{
			name:   "bad provider",
			mutate: func(in *TronSigningInput) { in.ProviderID = "Tron Grid" },
			want:   "Tron sweep signing requires a valid provider id",
		},
	} {
		input := base
		test.mutate(&input)
		err := validTronSigningInput(input, execution)
		if err == nil || !strings.Contains(err.Error(), test.want) {
			t.Fatalf("%s: err = %v, want %q", test.name, err, test.want)
		}
	}
}

// The signed-intent trigger's tron arm requires ref_block_number, expiration_ms and from_address.
func TestTronProtocolIdentityCarriesWhatTheTriggerReads(t *testing.T) {
	t.Parallel()
	signed, signer := buildRealTronTransaction(t, tronSigningTestTreasury, 1_000_000)

	encoded, err := marshalTronProtocolIdentity(signed)
	if err != nil {
		t.Fatalf("marshal the identity: %v", err)
	}
	document := string(encoded)
	for _, required := range []string{
		`"ref_block_number"`, `"expiration_ms"`, `"from_address"`,
	} {
		if !strings.Contains(document, required) {
			t.Fatalf("the identity document lacks %s: %s", required, document)
		}
	}
	// The trigger compares from_address with the allocation's address, which is the execution's source.
	if !strings.Contains(document, signer.Address()) {
		t.Fatalf("from_address is not the signing address %q: %s",
			signer.Address(), document)
	}
}

// Refuse before the trigger does: its refusal rolls back the allocation and the worker retries into it.
func TestIdentityMarshalRefusesAMissingKey(t *testing.T) {
	t.Parallel()
	// A hand-built document standing in for a future builder change.
	for _, missing := range []string{"ref_block_number", "expiration_ms", "from_address"} {
		document := map[string]any{
			"ref_block_number": int64(1),
			"expiration_ms":    int64(2),
			"from_address":     tronSigningTestTreasury,
		}
		delete(document, missing)
		err := requireTronIdentityKeys(document)
		if err == nil || !errors.Is(err, ErrExecutionSigning) ||
			!strings.Contains(err.Error(), "Tron protocol identity is missing "+missing) {
			t.Fatalf("an identity document missing %s gave %v, want that key named",
				missing, err)
		}
	}
	complete := map[string]any{
		"ref_block_number": int64(1),
		"expiration_ms":    int64(2),
		"from_address":     tronSigningTestTreasury,
	}
	if err := requireTronIdentityKeys(complete); err != nil {
		t.Fatalf("a complete identity document was refused: %v", err)
	}
	// A nil value fails the trigger's `->> 'x' IS NULL` test just like a missing key.
	complete["expiration_ms"] = nil
	err := requireTronIdentityKeys(complete)
	if err == nil || !errors.Is(err, ErrExecutionSigning) ||
		!strings.Contains(err.Error(), "Tron protocol identity is missing expiration_ms") {
		t.Fatalf("a nil expiration_ms gave %v, want that key named missing", err)
	}
}
