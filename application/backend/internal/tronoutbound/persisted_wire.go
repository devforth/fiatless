package tronoutbound

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/devforth/fiatless/application/backend/internal/chainhash"
	"math/big"
	"time"

	tronaddress "github.com/devforth/fiatless/application/backend/internal/blockchains/tron/address"
	"github.com/devforth/fiatless/application/backend/internal/blockchains/tron/javaproto"
	"github.com/devforth/fiatless/application/backend/internal/proto/tron/core"

	"google.golang.org/protobuf/proto"
)

const maxPersistedSignedTransactionWireBytes = 1 << 20

// Carries no decode or signer detail: corrupt bytes must not be echoed into a log.
var ErrPersistedTransactionEvidence = errors.New("invalid persisted Tron transaction evidence")

type PersistedSignedTransactionEvidence struct {
	WireBytes        []byte
	TxHash           string
	SHA256           [sha256.Size]byte
	ProtocolIdentity map[string]any
}

// Only the low two bytes of the reference block number are signed, so the caller supplies the number.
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
	// Re-marshalled, not a stored digest: that is what proves the id belongs to these bytes.
	rawBytes, err := proto.Marshal(decoded.RawData)
	if err != nil {
		return SignedTransaction{}, ErrPersistedTransactionEvidence
	}
	// The body hash is the id and what was signed; SHA256() is the wire digest.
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
		wire:       wire,
		txHash:     evidence.TxHash,
		digest:     sha256.Sum256(wire),
		parameters: parameters,
		identity:   identity,
	}, nil
}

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
		if err := javaproto.Unmarshal(contract.Parameter.Value, &body); err != nil {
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
		if err := javaproto.Unmarshal(contract.Parameter.Value, &body); err != nil {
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

// The recipient is the trailing 20 bytes with the 0x41 prefix put back.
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

// By value: the persisted document went through JSON, so its numbers are float64, not int64.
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

// %.0f for float64: %v prints large values in scientific notation; millisecond epochs are exact.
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

// Bare lowercase hex, as Tron spells it; internal/chainhash also backs the database CHECK's regex.
func tronHash(raw []byte) string {
	normalized, err := chainhash.Transaction(chainhash.Tron, hex.EncodeToString(raw))
	if err != nil {
		// Unreachable for a sha256 digest; an empty id fails every comparison instead of being stored.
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
