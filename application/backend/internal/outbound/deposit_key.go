package outbound

import (
	"errors"
	"strconv"
	"strings"

	"github.com/google/uuid"
)

// A deposit wallet's key: the path its address was derived at, and the address that path must derive again.
type DepositKey struct {
	// The deposit wallet's id, which names the key in signed_transaction_intents.
	WalletID       uuid.UUID
	DerivationPath string
	Address        string
}

// Every refusal of a deposit key but a done context; it carries no detail, as a key's own errors may.
var ErrDepositKeyMismatch = errors.New("the deposit key does not derive the recorded address")

// Every family's sweep ends and sets its wallet's asset aside under this code; the metrics count it by name.
const DepositKeyMismatchCode = "deposit_key_mismatch"

func (key DepositKey) Reference() string { return "local-deposit-key-v1:" + key.WalletID.String() }

// The index the path names, only if pathOf gives that exact path back for it.
func (key DepositKey) Index(pathOf func(index uint32) string) (uint32, bool) {
	text := strings.TrimSuffix(key.DerivationPath[strings.LastIndexByte(key.DerivationPath, '/')+1:], "'")
	if text == "" || (len(text) > 1 && text[0] == '0') {
		return 0, false
	}
	index, err := strconv.ParseUint(text, 10, 31)
	if err != nil {
		return 0, false
	}
	return uint32(index), pathOf(uint32(index)) == key.DerivationPath
}

func TreasuryKeyReference(blockchainID uuid.UUID) string {
	return "local-chain-signer-binding-v1:" + blockchainID.String()
}

// A deposit key's signer names its key; any other signer is the network's treasury.
func KeyReference(signer any, blockchainID uuid.UUID) string {
	if named, ok := signer.(interface{ KeyReference() string }); ok {
		return named.KeyReference()
	}
	return TreasuryKeyReference(blockchainID)
}

// Embedded by a value that holds key material, so neither fmt nor JSON prints it.
type Redacted struct{}

func (Redacted) String() string { return "redacted" }

func (Redacted) GoString() string { return "redacted" }

func (Redacted) MarshalJSON() ([]byte, error) { return []byte(`"redacted"`), nil }
