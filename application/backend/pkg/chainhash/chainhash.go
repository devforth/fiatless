// Package chainhash declares each chain's native hash spelling: evm 0x-lower, tron and bitcoin bare lower, xrpl bare
// UPPER, solana base58. Only EVM and Tron rows store it: Bitcoin, Solana and XRPL rows hold 0x-hex, as
// schemaupgrade's TestChainhashAdoptionIsExactlyWhatTheSchemaEnforces pins.
package chainhash

import (
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/btcsuite/btcd/address/v2/base58"
)

// Values match signed_transaction_intents.protocol.
type Protocol string

const (
	EVM     Protocol = "evm"
	Tron    Protocol = "tron"
	Bitcoin Protocol = "bitcoin"
	Solana  Protocol = "solana"
	XRPL    Protocol = "xrpl"
)

// Fixed order keeps generated SQL and test output stable.
var Protocols = []Protocol{EVM, Tron, Bitcoin, Solana, XRPL}

type encoding int

const (
	hexPrefixedLower encoding = iota
	hexBareLower
	hexBareUpper
	base58Encoding // Bitcoin alphabet
)

// 32 bytes everywhere except a Solana transaction, identified by its 64-byte signature.
const (
	hashBytes      = 32
	solanaSigBytes = 64
)

type rule struct {
	encoding encoding
	bytes    int
	pattern  string
}

// Base58 lengths vary (64 bytes: 86-88 chars, 32 bytes: 43-44) because each leading zero byte becomes one "1".
var (
	txRules = map[Protocol]rule{
		EVM:     {hexPrefixedLower, hashBytes, `^0x[0-9a-f]{64}$`},
		Tron:    {hexBareLower, hashBytes, `^[0-9a-f]{64}$`},
		Bitcoin: {hexBareLower, hashBytes, `^[0-9a-f]{64}$`},
		XRPL:    {hexBareUpper, hashBytes, `^[0-9A-F]{64}$`},
		Solana:  {base58Encoding, solanaSigBytes, `^[1-9A-HJ-NP-Za-km-z]{86,88}$`},
	}
	blockRules = map[Protocol]rule{
		EVM:     {hexPrefixedLower, hashBytes, `^0x[0-9a-f]{64}$`},
		Tron:    {hexBareLower, hashBytes, `^[0-9a-f]{64}$`},
		Bitcoin: {hexBareLower, hashBytes, `^[0-9a-f]{64}$`},
		XRPL:    {hexBareUpper, hashBytes, `^[0-9A-F]{64}$`},
		Solana:  {base58Encoding, hashBytes, `^[1-9A-HJ-NP-Za-km-z]{43,44}$`},
	}
)

// Liberal input (0x optional, any hex case, Solana base58 or hex); exact output.
func Transaction(protocol Protocol, raw string) (string, error) {
	return canonical(protocol, raw, txRules, "transaction", rejectZero)
}

func Block(protocol Protocol, raw string) (string, error) {
	return canonical(protocol, raw, blockRules, "block", rejectZero)
}

// Allows the all-zero hash (genesis has no parent); Block must keep refusing it.
func ParentBlock(protocol Protocol, raw string) (string, error) {
	return canonical(protocol, raw, blockRules, "parent block", allowZero)
}

// Not a regex match: the right bytes spelled another way would store one transaction under two identities.
func ValidTransaction(protocol Protocol, value string) bool {
	got, err := Transaction(protocol, value)
	return err == nil && got == value
}

// Migrations build their CHECKs from this; it must accept exactly what Transaction emits.
func TransactionPattern(protocol Protocol) (string, bool) {
	r, ok := txRules[protocol]
	return r.pattern, ok
}

func BlockPattern(protocol Protocol) (string, bool) {
	r, ok := blockRules[protocol]
	return r.pattern, ok
}

type zeroPolicy bool

const (
	rejectZero zeroPolicy = false
	allowZero  zeroPolicy = true
)

func canonical(
	protocol Protocol, raw string, rules map[Protocol]rule, kind string, zeros zeroPolicy,
) (string, error) {
	r, ok := rules[protocol]
	if !ok {
		return "", fmt.Errorf("chainhash: no %s hash spelling for protocol %q", kind, protocol)
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("chainhash: empty %s hash for protocol %q", kind, protocol)
	}
	decoded, err := decode(trimmed, r)
	if err != nil {
		return "", fmt.Errorf("chainhash: %s hash for protocol %q: %w", kind, protocol, err)
	}
	if len(decoded) != r.bytes {
		return "", fmt.Errorf("chainhash: %s hash for protocol %q is %d bytes, want %d",
			kind, protocol, len(decoded), r.bytes)
	}
	if zeros == rejectZero && isZero(decoded) {
		// Zero is a node's "no such block" sentinel; stored, every such answer would collide on one row.
		return "", fmt.Errorf("chainhash: %s hash for protocol %q is all zero", kind, protocol)
	}
	switch r.encoding {
	case hexPrefixedLower:
		return "0x" + hex.EncodeToString(decoded), nil
	case hexBareLower:
		return hex.EncodeToString(decoded), nil
	case hexBareUpper:
		return strings.ToUpper(hex.EncodeToString(decoded)), nil
	case base58Encoding:
		return base58.Encode(decoded), nil
	}
	return "", fmt.Errorf("chainhash: unhandled encoding for protocol %q", protocol)
}

// Base58 protocols accept hex too: the lengths never overlap, so hex is tried only at exactly the hex length.
func decode(value string, r rule) ([]byte, error) {
	body := strings.TrimPrefix(strings.TrimPrefix(value, "0x"), "0X")
	if len(body) == r.bytes*2 && isHex(body) {
		return hex.DecodeString(body)
	}
	if r.encoding == base58Encoding {
		// The untrimmed value: "0x" is not a base58 prefix, and a caller that sent one meant hex.
		decoded := base58.Decode(value)
		if len(decoded) == 0 {
			return nil, fmt.Errorf("value is neither %d-byte hex nor base58", r.bytes)
		}
		return decoded, nil
	}
	return nil, fmt.Errorf("value is not %d-byte hex", r.bytes)
}

func isHex(value string) bool {
	for _, c := range value {
		switch {
		case c >= '0' && c <= '9', c >= 'a' && c <= 'f', c >= 'A' && c <= 'F':
		default:
			return false
		}
	}
	return true
}

func isZero(value []byte) bool {
	for _, b := range value {
		if b != 0 {
			return false
		}
	}
	return true
}
