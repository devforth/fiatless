// Package chainhash decides how a transaction or block hash is spelled when
// this deployment stores it.
//
// Every chain gets its own native spelling -- the one its own nodes, explorers
// and support tickets use -- because the alternative costs a translation at
// every boundary where a stored hash meets the outside world, and a translation
// that is missing at one of those boundaries reads as "not found" rather than
// as an error.
//
//	evm      0x-prefixed lowercase hex, which is what a node returns
//	tron     bare lowercase hex
//	bitcoin  bare lowercase hex
//	xrpl     bare UPPERCASE hex, which is what rippled returns
//	solana   base58, because a Solana signature is not a hex string
//
// The rule that matters is not "one spelling everywhere" -- it never was, the
// chains disagree -- but "one spelling per protocol, decided in one place".
// Parsing is liberal and emission is exact: Canonical accepts whatever a node,
// an indexer or an operator hands over and returns the single spelling this
// deployment stores, so two spellings of one transaction cannot both be
// written. Pattern returns the same rule as a POSIX regex, so the database
// enforces exactly what this package emits and the two cannot drift.
//
// A protocol with no entry here is refused rather than passed through. That is
// the failure this package exists to prevent: a family added later that stores
// whatever its decoder happened to produce.
package chainhash

import (
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/btcsuite/btcd/address/v2/base58"
)

// Protocol names a chain family. The values are the ones
// signed_transaction_intents.protocol already carries, so Go and SQL agree on
// the discriminator as well as on the spelling.
type Protocol string

const (
	EVM     Protocol = "evm"
	Tron    Protocol = "tron"
	Bitcoin Protocol = "bitcoin"
	Solana  Protocol = "solana"
	XRPL    Protocol = "xrpl"
)

// Protocols is every family this package can spell, in a fixed order so
// generated SQL and test output are stable.
var Protocols = []Protocol{EVM, Tron, Bitcoin, Solana, XRPL}

// encoding is how one protocol writes a hash of a given byte length.
type encoding int

const (
	hexPrefixedLower encoding = iota // 0x + lowercase hex
	hexBareLower                     // lowercase hex
	hexBareUpper                     // UPPERCASE hex
	base58Encoding                   // base58, Bitcoin alphabet
)

// A transaction hash and a block hash are 32 bytes on every chain here except
// a Solana transaction, which is identified by its 64-byte signature.
const (
	hashBytes      = 32
	solanaSigBytes = 64
)

type rule struct {
	encoding encoding
	bytes    int
	pattern  string
}

// Base58 of exactly 64 bytes is 86 to 88 characters, and of 32 bytes 43 to 44,
// because leading zero bytes each become one "1" rather than shortening the
// number. The ranges are what the database can check without a decoder.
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

// Transaction returns the spelling this deployment stores for a transaction
// hash on this protocol.
//
// Input is parsed liberally -- an "0x" prefix is optional, hex case is
// ignored, and a Solana signature may arrive as base58 or as hex -- so a
// caller never has to know which of its sources spelled it which way. The
// output is exact.
func Transaction(protocol Protocol, raw string) (string, error) {
	return canonical(protocol, raw, txRules, "transaction", rejectZero)
}

// Block returns the spelling this deployment stores for a block hash. Same
// rules as Transaction, except that a Solana blockhash is 32 bytes where its
// transaction signature is 64.
func Block(protocol Protocol, raw string) (string, error) {
	return canonical(protocol, raw, blockRules, "block", rejectZero)
}

// ParentBlock is Block for the hash a block names as its predecessor.
//
// It differs in exactly one way: the all-zero hash is allowed, because the
// genesis block has no predecessor and every chain here spells that absence as
// zeros. Block itself must keep rejecting it -- a zero value there is a node
// saying "no such block", and storing it would collide every such answer onto
// one identity -- so the two cases cannot share one function.
func ParentBlock(protocol Protocol, raw string) (string, error) {
	return canonical(protocol, raw, blockRules, "parent block", allowZero)
}

// ValidTransaction reports whether value is already exactly what Transaction
// would return. It is deliberately not a regex match: a value that decodes to
// the right bytes but is spelled another way is not valid, because storing it
// would put one transaction in the table under two identities.
func ValidTransaction(protocol Protocol, value string) bool {
	got, err := Transaction(protocol, value)
	return err == nil && got == value
}

// ValidBlock is ValidTransaction for a block hash.
func ValidBlock(protocol Protocol, value string) bool {
	got, err := Block(protocol, value)
	return err == nil && got == value
}

// TransactionPattern is the POSIX regex the database uses for this protocol's
// transaction hashes, and BlockPattern the same for block hashes. The
// migrations build their CHECK constraints from these, and a test asserts the
// regex and this package accept the same strings -- a CHECK that disagrees with
// the writer is how a lane becomes permanently unsatisfiable.
func TransactionPattern(protocol Protocol) (string, bool) {
	r, ok := txRules[protocol]
	return r.pattern, ok
}

// BlockPattern is TransactionPattern for block hashes.
func BlockPattern(protocol Protocol) (string, bool) {
	r, ok := blockRules[protocol]
	return r.pattern, ok
}

// zeroPolicy says whether the all-zero hash is a real value in this position.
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
		// Every chain's zero hash is a sentinel some node returns for "no such
		// block" or "not mined yet". Stored, it collides with every other
		// caller that did the same. A genesis parent is the one position where
		// zeros mean something, and ParentBlock is how a caller says so.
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

// decode turns any spelling a caller might hold into bytes.
//
// For a base58 protocol both alphabets are accepted, and they cannot be
// confused: a 64-byte value is 128 hex characters or 86-88 base58 ones, and a
// 32-byte value 64 against 43-44, so the lengths never overlap. Hex is tried
// first and only when the string is entirely hex digits of exactly the right
// length, so a base58 signature that happens to contain only [a-f0-9] cannot
// be read as hex -- it would be the wrong length.
func decode(value string, r rule) ([]byte, error) {
	body := strings.TrimPrefix(strings.TrimPrefix(value, "0x"), "0X")
	if len(body) == r.bytes*2 && isHex(body) {
		return hex.DecodeString(body)
	}
	if r.encoding == base58Encoding {
		// Only the untrimmed value: "0x" is not a base58 prefix, and a caller
		// that sent one meant hex.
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
