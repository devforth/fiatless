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

// buildRealTronTransaction signs an actual Tron transaction with a fresh key, so
// these tests exercise tronoutbound's real builder rather than a fake. A fake
// would let the assertions drift from what the builder actually produces, which
// is precisely the coupling under test.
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

// TestTronSigningRefusesAForeignSigner is the custody check, and the most
// important test here.
//
// tronoutbound's builder derives its `from` from signer.Address(), NOT from
// Request.From — so the address that actually signs is whatever key was resolved.
// If the resolver returned a key for a different wallet, the transaction would be
// perfectly valid and would move a stranger's funds. The only thing standing
// between those two facts is comparing the signed source against the execution
// row.
func TestTronSigningRefusesAForeignSigner(t *testing.T) {
	signed, signer := buildRealTronTransaction(t, tronSigningTestTreasury, 1_000_000)
	input := TronSigningInput{
		Signed:       signed,
		KeyReference: "local://fiatless-test/tron/sweep",
		KeyVersion:   "version-1",
		ProviderID:   "trongrid",
	}

	// The happy path: the execution names the address that signed.
	own := preparationExecutionRow{
		BlockchainID:  uuid.New(),
		SourceAddress: signer.Address(),
	}
	if err := validTronSigningInput(input, own); err != nil {
		t.Fatalf("a correctly-signed transaction was refused: %v", err)
	}

	// A different wallet's execution must be refused, and specifically as a
	// custody fault rather than a generic conflict.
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

// TestTronSigningRefusesIncompleteEvidence covers the remaining inputs that
// cannot produce a valid row, each failing before any statement runs so the error
// names the missing value rather than a constraint.
func TestTronSigningRefusesIncompleteEvidence(t *testing.T) {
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

// TestTronProtocolIdentityCarriesWhatTheTriggerReads binds the builder's output to
// the schema's requirement.
//
// validate_new_evm_sweep_signed_intent's tron arm demands ref_block_number,
// expiration_ms and from_address in the identity document. The builder happens to
// emit exactly those, which is why the document is reusable — but "happens to" is
// not a contract, so this test makes it one. If tronoutbound ever renames a key,
// every Tron sweep would fail at INSERT with a trigger error naming a JSON path.
func TestTronProtocolIdentityCarriesWhatTheTriggerReads(t *testing.T) {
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
	// from_address must be the address that SIGNED, because the trigger compares
	// it to the allocation's address — and the allocation's address is the
	// execution's source.
	if !strings.Contains(document, signer.Address()) {
		t.Fatalf("from_address is not the signing address %q: %s",
			signer.Address(), document)
	}
}

// TestIdentityMarshalRefusesAMissingKey proves the pre-check fails closed rather
// than letting the trigger catch it.
//
// The trigger would refuse it too, but with SQLSTATE 23514 naming a JSON path
// inside a plpgsql function — and by then the allocation row is already written,
// so the whole transaction rolls back and the worker retries into the same wall.
func TestIdentityMarshalRefusesAMissingKey(t *testing.T) {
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
	// A present-but-nil value is as useless as a missing key: the trigger's
	// `->> 'x' IS NULL` test would fail on it.
	complete["expiration_ms"] = nil
	err := requireTronIdentityKeys(complete)
	if err == nil || !errors.Is(err, ErrExecutionSigning) ||
		!strings.Contains(err.Error(), "Tron protocol identity is missing expiration_ms") {
		t.Fatalf("a nil expiration_ms gave %v, want that key named missing", err)
	}
}

// TestParametersAliasesItsSlices pins the upstream behaviour the sidecar writer
// defends against.
//
// tronoutbound.Parameters() is a plain struct copy, so RefBlockBytes and
// RefBlockHash share their backing arrays with the SignedTransaction and with
// every other caller. The sidecar writer copies them before binding them as
// statement arguments. This test exists so that if tronoutbound ever starts
// deep-copying, the defence is known to be redundant rather than merely assumed
// necessary — and so nobody removes the copy on the assumption it already is.
func TestParametersAliasesItsSlices(t *testing.T) {
	signed, _ := buildRealTronTransaction(t, tronSigningTestTreasury, 1_000_000)

	first := signed.Parameters()
	second := signed.Parameters()
	if len(first.RefBlockBytes) != 2 || len(second.RefBlockHash) != 8 {
		t.Fatalf("unexpected reference block widths: %d/%d",
			len(first.RefBlockBytes), len(second.RefBlockHash))
	}
	original := first.RefBlockBytes[0]
	first.RefBlockBytes[0] = original ^ 0xff
	aliased := second.RefBlockBytes[0] != original
	// Restore, so a later assertion in this test is not reading corrupted state.
	first.RefBlockBytes[0] = original

	if !aliased {
		t.Skip("tronoutbound.Parameters() now deep-copies; the sidecar's copy is redundant but harmless")
	}
}
