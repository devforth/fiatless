package evmoutbound

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"

	"github.com/ethereum/go-ethereum/common"
)

const maxPersistedSignedTransactionWireBytes = 1 << 20

// Carries no decode or signer detail, so corrupt persistence exposes nothing.
var ErrPersistedTransactionEvidence = errors.New("invalid persisted EVM transaction evidence")

type PersistedSignedTransactionEvidence struct {
	WireBytes        []byte
	TxHash           string
	SHA256           [sha256.Size]byte
	ProtocolIdentity ProtocolIdentity
}

func VerifyPersistedSignedTransaction(
	evidence PersistedSignedTransactionEvidence,
	expectedSourceAddress string,
	request Request,
) (SignedTransaction, error) {
	if !canonicalLowerAddress(expectedSourceAddress) ||
		len(evidence.WireBytes) == 0 ||
		len(evidence.WireBytes) > maxPersistedSignedTransactionWireBytes {
		return SignedTransaction{}, ErrPersistedTransactionEvidence
	}

	hash, ok := canonicalTransactionHash(evidence.TxHash)
	if !ok {
		return SignedTransaction{}, ErrPersistedTransactionEvidence
	}
	wire := bytes.Clone(evidence.WireBytes)
	if sha256.Sum256(wire) != evidence.SHA256 {
		return SignedTransaction{}, ErrPersistedTransactionEvidence
	}

	validated, err := validateRequest(request)
	if err != nil {
		return SignedTransaction{}, ErrPersistedTransactionEvidence
	}
	verified, err := verifySignedTransaction(
		wire,
		hash,
		common.HexToAddress(expectedSourceAddress),
		validated,
	)
	if err != nil {
		return SignedTransaction{}, ErrPersistedTransactionEvidence
	}
	if verified.TxHash() != evidence.TxHash ||
		verified.SHA256() != evidence.SHA256 ||
		verified.ProtocolIdentity() != evidence.ProtocolIdentity {
		return SignedTransaction{}, ErrPersistedTransactionEvidence
	}
	return verified, nil
}

func canonicalTransactionHash(value string) (common.Hash, bool) {
	if len(value) != 66 || !strings.HasPrefix(value, "0x") || value != strings.ToLower(value) {
		return common.Hash{}, false
	}
	decoded, err := hex.DecodeString(value[2:])
	if err != nil || len(decoded) != common.HashLength {
		return common.Hash{}, false
	}
	return common.BytesToHash(decoded), true
}
