package tronoutbound

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	tronaddress "fiatless/pkg/blockchains/tron/address"
	"fiatless/pkg/proto/tron/core"

	"google.golang.org/protobuf/proto"
)

const maxPersistedSignedTransactionWireBytes = 1 << 20

// ErrPersistedTransactionEvidence is returned when persisted evidence is
// incomplete, malformed, or inconsistent with itself.
//
// It is deliberately a single stable error with no decode or signer detail
// attached. Persisted-bytes corruption is exactly the case where a verbose error
// would echo attacker-influenced content into a log line.
var ErrPersistedTransactionEvidence = errors.New("invalid persisted Tron transaction evidence")

// PersistedSignedTransactionEvidence is the secret-free evidence a durable row
// holds about one signed Tron transaction.
type PersistedSignedTransactionEvidence struct {
	WireBytes        []byte
	TxHash           string
	SHA256           [sha256.Size]byte
	ProtocolIdentity map[string]any
}

// VerifyPersistedSignedTransaction re-derives everything about a persisted Tron
// transaction from its bytes and refuses any disagreement.
//
// # Why re-derive rather than trust the row
//
// A replay path returns persisted evidence instead of signing again. If it
// trusted the row's own summary of itself, then a row whose bytes had been
// corrupted, swapped, or written by an earlier buggy version would be replayed as
// if it were the transaction the plan authorised. Every check below closes one
// version of that:
//
//   - the SHA-256 must cover the exact bytes, so the digest cannot belong to
//     different bytes;
//   - the transaction id must be the hash of the DECODED raw_data, which is what
//     a Tron node computes — so a row cannot claim a hash its bytes do not have;
//   - the signature must recover to the address the caller expects, which is what
//     makes "these bytes spend from this wallet" a proof rather than a label;
//   - the decoded contract must produce the same from/to/amount/contract the
//     stored protocol identity claims, so the identity cannot describe a
//     different transfer than the bytes perform.
//
// It is shared by the withdrawal and sweep lanes on purpose: both persist the
// same bytes with the same serializer, and a second verifier would be a second
// set of these four checks to keep in agreement.
// # Why the reference block number is an argument
//
// Tron's signed body carries only `ref_block_bytes` -- the LOW TWO BYTES of the
// height -- and `ref_block_hash`. The full block number is NOT in the signed
// bytes and cannot be re-derived from them. So it is supplied by the caller from
// the typed column that does store it (tron_sweep_transaction_intents for the
// sweep lane, tron_transaction_intents for withdrawals), and what this function
// verifies is that its low two bytes match the ones the bytes actually carry.
//
// That is a partial check, and saying so is the point: it catches a wholly wrong
// number, and it cannot catch two heights 65,536 apart. Claiming to verify the
// number outright would be claiming a proof the protocol does not permit.
func VerifyPersistedSignedTransaction(
	evidence PersistedSignedTransactionEvidence,
	expectedSourceAddress string,
	expectedRefBlockNumber int64,
) (SignedTransaction, error) {
	if len(evidence.WireBytes) == 0 ||
		len(evidence.WireBytes) > maxPersistedSignedTransactionWireBytes {
		return SignedTransaction{}, ErrPersistedTransactionEvidence
	}
	if !canonicalTronTransactionHash(evidence.TxHash) {
		return SignedTransaction{}, ErrPersistedTransactionEvidence
	}
	if _, err := tronaddress.NewTronAddressFromBase58(expectedSourceAddress); err != nil {
		return SignedTransaction{}, ErrPersistedTransactionEvidence
	}

	wire := bytes.Clone(evidence.WireBytes)
	if sha256.Sum256(wire) != evidence.SHA256 {
		return SignedTransaction{}, ErrPersistedTransactionEvidence
	}

	var decoded core.Transaction
	if err := proto.Unmarshal(wire, &decoded); err != nil {
		return SignedTransaction{}, ErrPersistedTransactionEvidence
	}
	if decoded.RawData == nil || len(decoded.Signature) != 1 {
		return SignedTransaction{}, ErrPersistedTransactionEvidence
	}
	// The transaction id IS the hash of the marshalled body, which is also what
	// was signed. Re-marshalling here rather than reusing a stored digest is the
	// point: it proves the id belongs to these bytes.
	rawBytes, err := proto.Marshal(decoded.RawData)
	if err != nil {
		return SignedTransaction{}, ErrPersistedTransactionEvidence
	}
	// Two different hashes, and conflating them is easy. The BODY hash is the
	// transaction id and the thing that was signed; the WIRE hash is the integrity
	// digest over the complete signed envelope, and it is what SHA256() returns.
	bodyDigest := sha256.Sum256(rawBytes)
	if "0x"+hex.EncodeToString(bodyDigest[:]) != evidence.TxHash {
		return SignedTransaction{}, ErrPersistedTransactionEvidence
	}
	if err := verifyRecoveredSender(
		bodyDigest[:], decoded.Signature[0], expectedSourceAddress,
	); err != nil {
		return SignedTransaction{}, ErrPersistedTransactionEvidence
	}

	parameters, identity, err := decodeTronTransactionBody(
		decoded.RawData, expectedSourceAddress, expectedRefBlockNumber,
	)
	if err != nil {
		return SignedTransaction{}, ErrPersistedTransactionEvidence
	}
	if !sameTronProtocolIdentity(identity, evidence.ProtocolIdentity) {
		return SignedTransaction{}, ErrPersistedTransactionEvidence
	}
	return SignedTransaction{
		wire:   wire,
		txHash: evidence.TxHash,
		// The wire digest, matching what the builder stores. It was already
		// verified against evidence.SHA256 above.
		digest:     sha256.Sum256(wire),
		parameters: parameters,
		identity:   identity,
	}, nil
}

// decodeTronTransactionBody reads the body back into the same Parameters and
// identity the builder would have produced.
//
// Only the two contract types the builder can emit are accepted. A third type
// appearing here means the bytes were not produced by this system, and guessing
// at its shape would be inventing a transfer.
func decodeTronTransactionBody(
	raw *core.TransactionRaw,
	expectedSourceAddress string,
	expectedRefBlockNumber int64,
) (Parameters, map[string]any, error) {
	if len(raw.Contract) != 1 || raw.Contract[0] == nil ||
		raw.Contract[0].Parameter == nil {
		return Parameters{}, nil, errors.New("Tron body does not carry exactly one contract")
	}
	if len(raw.RefBlockBytes) != 2 || len(raw.RefBlockHash) != 8 {
		return Parameters{}, nil, errors.New("Tron body reference block is malformed")
	}
	// The two bytes the body carries must be the low two bytes of the height the
	// caller claims. This is the only part of the number the protocol lets us
	// check; see the note on VerifyPersistedSignedTransaction.
	if expectedRefBlockNumber < 0 {
		return Parameters{}, nil, errors.New("Tron reference block number is negative")
	}
	height := make([]byte, 8)
	binary.BigEndian.PutUint64(height, uint64(expectedRefBlockNumber))
	if !bytes.Equal(raw.RefBlockBytes, height[6:8]) {
		return Parameters{}, nil, errors.New(
			"Tron body reference bytes do not match the recorded block number")
	}
	parameters := Parameters{
		RefBlockNumber:       expectedRefBlockNumber,
		RefBlockBytes:        bytes.Clone(raw.RefBlockBytes),
		RefBlockHash:         bytes.Clone(raw.RefBlockHash),
		TransactionTimestamp: time.UnixMilli(raw.Timestamp).UTC(),
		Expiration:           time.UnixMilli(raw.Expiration).UTC(),
		FeeLimitSun:          raw.FeeLimit,
		SourceAddress:        expectedSourceAddress,
	}

	contract := raw.Contract[0]
	switch contract.Type {
	case core.Transaction_Contract_TransferContract:
		var body core.TransferContract
		if err := proto.Unmarshal(contract.Parameter.Value, &body); err != nil {
			return Parameters{}, nil, err
		}
		owner, err := base58Of(body.OwnerAddress)
		if err != nil {
			return Parameters{}, nil, err
		}
		if owner != expectedSourceAddress {
			return Parameters{}, nil, errors.New("Tron transfer owner is not the expected source")
		}
		destination, err := base58Of(body.ToAddress)
		if err != nil {
			return Parameters{}, nil, err
		}
		if body.Amount <= 0 {
			return Parameters{}, nil, errors.New("Tron transfer amount is not positive")
		}
		// A native transfer spends bandwidth, so a fee limit on one would be a
		// field the builder never sets.
		if raw.FeeLimit != 0 {
			return Parameters{}, nil, errors.New("a native Tron transfer carries a fee limit")
		}
		amount := big.NewInt(body.Amount)
		parameters.DestinationAddress = destination
		parameters.AmountSun = amount.String()
		return parameters, map[string]any{
			"from_address":     owner,
			"to":               destination,
			"amount_atomic":    amount.String(),
			"ref_block_number": expectedRefBlockNumber,
			"expiration_ms":    raw.Expiration,
			"asset_contract":   "",
		}, nil

	case core.Transaction_Contract_TriggerSmartContract:
		var body core.TriggerSmartContract
		if err := proto.Unmarshal(contract.Parameter.Value, &body); err != nil {
			return Parameters{}, nil, err
		}
		owner, err := base58Of(body.OwnerAddress)
		if err != nil {
			return Parameters{}, nil, err
		}
		if owner != expectedSourceAddress {
			return Parameters{}, nil, errors.New("Tron call owner is not the expected source")
		}
		contractAddress, err := base58Of(body.ContractAddress)
		if err != nil {
			return Parameters{}, nil, err
		}
		destination, amount, err := decodeTRC20TransferData(body.Data)
		if err != nil {
			return Parameters{}, nil, err
		}
		parameters.DestinationAddress = destination
		parameters.AmountSun = amount.String()
		parameters.ContractAddress = &contractAddress
		return parameters, map[string]any{
			"from_address":     owner,
			"to":               destination,
			"amount_atomic":    amount.String(),
			"ref_block_number": expectedRefBlockNumber,
			"expiration_ms":    raw.Expiration,
			"asset_contract":   contractAddress,
		}, nil
	}
	return Parameters{}, nil, fmt.Errorf(
		"unsupported Tron contract type %s", contract.Type,
	)
}

// decodeTRC20TransferData reverses trc20TransferData.
//
// The recipient word is the trailing 20 bytes with the 0x41 network prefix put
// BACK on. Reading the word as a complete address would produce a different
// address that happens to be well-formed — the same 21-vs-20 byte trap the
// encoder has, in the opposite direction.
func decodeTRC20TransferData(data []byte) (string, *big.Int, error) {
	selector, err := hex.DecodeString(trc20TransferSelector)
	if err != nil {
		return "", nil, err
	}
	if len(data) != len(selector)+64 {
		return "", nil, fmt.Errorf(
			"TRC-20 calldata is %d bytes, want %d", len(data), len(selector)+64)
	}
	if !bytes.Equal(data[:len(selector)], selector) {
		return "", nil, errors.New("TRC-20 calldata is not a transfer")
	}
	addressWord := data[len(selector) : len(selector)+32]
	// The leading 12 bytes of the word must be zero, or the value was never a
	// left-padded address and the trailing 20 bytes are not the whole of it.
	for _, b := range addressWord[:12] {
		if b != 0 {
			return "", nil, errors.New("TRC-20 recipient word is not a padded address")
		}
	}
	recipient, err := base58Of(append([]byte{0x41}, addressWord[12:]...))
	if err != nil {
		return "", nil, err
	}
	amount := new(big.Int).SetBytes(data[len(selector)+32:])
	if amount.Sign() <= 0 {
		return "", nil, errors.New("TRC-20 amount is not positive")
	}
	return recipient, amount, nil
}

// sameTronProtocolIdentity compares two identity documents by value.
//
// It is not a map equality: the persisted document has been through JSON, so its
// numbers arrive as float64 while the freshly derived ones are int64. Comparing
// with == or reflect.DeepEqual would therefore report every replay as corrupt.
// Rendering both sides to strings compares what the values MEAN rather than how
// they were transported.
func sameTronProtocolIdentity(derived, persisted map[string]any) bool {
	if len(persisted) != len(derived) {
		return false
	}
	for key, want := range derived {
		got, present := persisted[key]
		if !present || !sameIdentityValue(want, got) {
			return false
		}
	}
	return true
}

func sameIdentityValue(left, right any) bool {
	return identityValueString(left) == identityValueString(right)
}

// identityValueString renders an identity value canonically.
//
// float64 gets %.0f rather than %v because %v on a large float64 yields
// scientific notation ("1.5e+06"), which would never match the int64 side. Tron
// expirations are millisecond epochs — comfortably inside float64's exact integer
// range — so the rounding is lossless for the values that actually occur.
func identityValueString(value any) string {
	switch typed := value.(type) {
	case string:
		return typed
	case int64:
		return fmt.Sprintf("%d", typed)
	case int:
		return fmt.Sprintf("%d", typed)
	case float64:
		return fmt.Sprintf("%.0f", typed)
	case nil:
		return ""
	}
	return fmt.Sprintf("%v", value)
}

func canonicalTronTransactionHash(value string) bool {
	if len(value) != 66 || !strings.HasPrefix(value, "0x") ||
		value != strings.ToLower(value) {
		return false
	}
	decoded, err := hex.DecodeString(value[2:])
	return err == nil && len(decoded) == sha256.Size
}

func base58Of(raw []byte) (string, error) {
	decoded, err := tronaddress.NewTronAddressFromBytes(raw)
	if err != nil {
		return "", err
	}
	return decoded.String(), nil
}
