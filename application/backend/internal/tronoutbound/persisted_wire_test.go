package tronoutbound

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"maps"
	"math/big"
	"testing"
	"time"

	tronaddress "github.com/devforth/fiatless/application/backend/internal/blockchains/tron/address"
	"github.com/devforth/fiatless/application/backend/internal/proto/tron/core"

	"github.com/ethereum/go-ethereum/crypto"
	"google.golang.org/protobuf/proto"
)

const persistedWireTestDestination = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"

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
	if len(parameters.RefBlockBytes) != 2 || len(parameters.RefBlockHash) != 8 {
		t.Fatalf("reference block decoded as %d/%d bytes, want 2/8",
			len(parameters.RefBlockBytes), len(parameters.RefBlockHash))
	}
	if parameters.Expiration.Sub(parameters.TransactionTimestamp) != 30*time.Minute {
		t.Fatalf("expiration window decoded as %s",
			parameters.Expiration.Sub(parameters.TransactionTimestamp))
	}
}

func TestPersistedTRC20TransactionRoundTrips(t *testing.T) {
	t.Parallel()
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

	// The signature recovers to the real signer, so a foreign expected source must fail.
	if _, err := VerifyPersistedSignedTransaction(
		base, persistedWireTestDestination, 9_876_543,
	); !errors.Is(err, ErrPersistedTransactionEvidence) {
		t.Fatalf("a foreign expected source gave %v", err)
	}
	for _, address := range []string{"", "0xab", "not-an-address"} {
		if _, err := VerifyPersistedSignedTransaction(base, address, 9_876_543); err == nil {
			t.Fatalf("expected source %q was accepted", address)
		}
	}
}

// A persisted body is read as java-tron will execute it: a field repeated behind a tag past 32 bits is the last.
func TestPersistedBodiesAreReadAsJavaTronWillExecuteThem(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	signer, err := NewKeySigner(key)
	if err != nil {
		t.Fatal(err)
	}
	other, err := tronaddress.NewTronAddressFromBase58("TLa2f6VPqDgRE67v1736s7bJ8Ray5wYjU7")
	if err != nil {
		t.Fatal(err)
	}
	selector, err := hex.DecodeString(trc20TransferSelector)
	if err != nil {
		t.Fatal(err)
	}
	// transfer(other, 7) as TRC-20 calldata.
	data := append(append(append(selector, make([]byte, 12)...), other.Bytes()[1:]...), big.NewInt(7).FillBytes(make([]byte, 32))...)
	token := persistedWireTestDestination

	for name, test := range map[string]struct {
		contract *string
		feeLimit int64
		tail     []byte
	}{
		// 98 80 80 80 10 is amount, field 3, to protobuf-java.
		"a native amount": {nil, 0, []byte{0x98, 0x80, 0x80, 0x80, 0x10, 0x07}},
		// a2 80 80 80 10 is data, field 4.
		"TRC-20 calldata": {&token, 15_000_000, append([]byte{0xa2, 0x80, 0x80, 0x80, 0x10, byte(len(data))}, data...)},
	} {
		timestamp := time.Now().UTC().Truncate(time.Millisecond)
		signed, err := BuildSignedTransaction(signer, Request{
			RefBlockNumber: 9_876_543, RefBlockID: make([]byte, 32),
			Timestamp: timestamp, Expiration: timestamp.Add(30 * time.Minute), Contract: test.contract,
			FeeLimitSun: test.feeLimit,
			From:        signer.Address(), To: persistedWireTestDestination, AmountSun: big.NewInt(1_500_000),
		})
		if err != nil {
			t.Fatal(err)
		}
		var transaction core.Transaction
		if err := proto.Unmarshal(signed.WireBytes(), &transaction); err != nil {
			t.Fatal(err)
		}
		parameter := transaction.RawData.Contract[0].Parameter
		parameter.Value = append(parameter.Value, test.tail...)
		raw, err := proto.Marshal(transaction.RawData)
		if err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256(raw)
		signature, err := signer.Sign(digest[:])
		if err != nil {
			t.Fatal(err)
		}
		transaction.Signature = [][]byte{signature}
		wire, err := proto.Marshal(&transaction)
		if err != nil {
			t.Fatal(err)
		}
		want := persistedWireTestDestination
		if test.contract != nil {
			want = other.String()
		}
		identity := maps.Clone(signed.ProtocolIdentity())
		identity["amount_atomic"], identity["to"] = "7", want

		verified, err := VerifyPersistedSignedTransaction(PersistedSignedTransactionEvidence{
			WireBytes: wire, TxHash: tronHash(digest[:]), SHA256: sha256.Sum256(wire), ProtocolIdentity: identity,
		}, signer.Address(), 9_876_543)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := verified.Parameters(); got.AmountSun != "7" || got.DestinationAddress != want {
			t.Fatalf("%s: %s to %s, want the 7 to %s java-tron executes", name, got.AmountSun, got.DestinationAddress, want)
		}
	}
}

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
	persisted["expiration_ms"] = float64(1753553000001)
	if sameTronProtocolIdentity(derived, persisted) {
		t.Fatal("a differing expiration compared equal")
	}
}
