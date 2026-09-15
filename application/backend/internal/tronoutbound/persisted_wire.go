package tronoutbound

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fiatless/pkg/chainhash"
	"fmt"
	"math/big"
	"time"

	tronaddress "fiatless/pkg/blockchains/tron/address"
	"fiatless/pkg/proto/tron/core"

	"google.golang.org/protobuf/proto"
)

const maxPersistedSignedTransactionWireBytes = 1 << 20

// ErrPersistedTransactionEvidence is returned when persisted evidence is
// incomplete, malformed, or inconsistent. It carries no decode or signer
// detail: corrupt bytes are exactly what must not be echoed into a log.
var ErrPersistedTransactionEvidence = errors.New("invalid persisted Tron transaction evidence")

// PersistedSignedTransactionEvidence is the secret-free evidence a durable row
// holds about one signed Tron transaction.
type PersistedSignedTransactionEvidence struct {
	WireBytes        []byte
	TxHash           string
	SHA256           [sha256.Size]byte
	ProtocolIdentity map[string]any
}

// VerifyPersistedSignedTransaction re-derives a persisted Tron transaction
// from its bytes and refuses any disagreement: the SHA-256 must cover the
// bytes, the id must be the hash of the decoded raw_data, the signature must
// recover to the expected address, and the decoded contract must match the
// stored identity. Shared by the withdrawal and sweep lanes. Only the low two
// bytes of the reference block number are in the signed bytes, so the caller
// supplies the number and only those bytes are verified.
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
	// Re-marshalled rather than reusing a stored digest: that is what proves
	// the id belongs to these bytes.
	rawBytes, err := proto.Marshal(decoded.RawData)
	if err != nil {
		return SignedTransaction{}, ErrPersistedTransactionEvidence
	}
	// The body hash is the id and what was signed; the wire hash is the
	// integrity digest SHA256() returns.
	bodyDigest := sha256.Sum256(rawBytes)
	if tronHash(bodyDigest[:]) != evidence.TxHash {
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
		// The wire digest, already verified against evidence.SHA256.
		digest:     sha256.Sum256(wire),
		parameters: parameters,
		identity:   identity,
	}, nil
}

// decodeTronTransactionBody reads the body back into the Parameters and
// identity the builder would have produced. Only the two contract types the
// builder emits are accepted.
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
	// Only the low two bytes of the height are in the body; see
	// VerifyPersistedSignedTransaction.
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
		// A native transfer spends bandwidth; the builder never sets a fee limit on one.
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

// decodeTRC20TransferData reverses trc20TransferData: the recipient is the
// trailing 20 bytes with the 0x41 prefix put back, the encoder's 21-vs-20 byte
// trap in reverse.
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
	// Non-zero padding means the word was never a left-padded address.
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

// sameTronProtocolIdentity compares two identity documents by value: the
// persisted one has been through JSON, so its numbers are float64 while the
// derived ones are int64, and DeepEqual would report every replay as corrupt.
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

// identityValueString renders a value canonically. float64 gets %.0f because
// %v on a large float yields scientific notation; millisecond epochs are exact
// in float64.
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

// tronHash spells a Tron transaction id the way Tron itself does -- bare
// lowercase hex -- and canonicalTronTransactionHash asks whether a stored value
// is already exactly that. Both defer to pkg/chainhash, which is also where the
// database CHECK's regex comes from, so the signer and the constraint cannot
// disagree about what a Tron hash looks like.
func tronHash(raw []byte) string {
	normalized, err := chainhash.Transaction(chainhash.Tron, hex.EncodeToString(raw))
	if err != nil {
		// Unreachable for a sha256 digest, which is always 32 bytes and never
		// all zero for a real transaction body; an empty string fails the
		// equality checks above rather than storing a half-formed hash.
		return ""
	}
	return normalized
}

func canonicalTronTransactionHash(value string) bool {
	return chainhash.ValidTransaction(chainhash.Tron, value)
}

func base58Of(raw []byte) (string, error) {
	decoded, err := tronaddress.NewTronAddressFromBytes(raw)
	if err != nil {
		return "", err
	}
	return decoded.String(), nil
}
