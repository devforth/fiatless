package tokenmeta

import (
	"bytes"
	"encoding/binary"
	"strings"
	"unicode"
	"unicode/utf8"
)

// The first four bytes of keccak256 of each ERC-20 getter's signature, as hex.
// Tron's TVM is the EVM, so a TRC-20 answers the same selectors.
const (
	SelectorDecimals = "313ce567" // decimals()
	SelectorSymbol   = "95d89b41" // symbol()
	SelectorName     = "06fdde03" // name()
)

// MaxStringBytes caps a name or symbol; anything longer is not one.
const MaxStringBytes = 100

// DecodeUint8 reads a uint8 ABI word: exactly 32 bytes, the value in the last
// one and nothing above it. A missing, short or oversized answer is not a
// decimals value.
func DecodeUint8(word []byte) (int, bool) {
	if len(word) != 32 {
		return 0, false
	}
	for _, b := range word[:31] {
		if b != 0 {
			return 0, false
		}
	}
	return int(word[31]), true
}

// DecodeString reads an ABI string: dynamic (offset, length, bytes) first,
// then bytes32 for the tokens that predate the standard. Anything that is not
// printable UTF-8 of at most MaxStringBytes is not a name, and yields "".
func DecodeString(word []byte) string {
	if len(word) >= 64 {
		offset, ok := wordInt(word[:32])
		if !ok || offset+32 > len(word) {
			return ""
		}
		length, ok := wordInt(word[offset : offset+32])
		if !ok || offset+32+length > len(word) {
			return ""
		}
		return Printable(word[offset+32 : offset+32+length])
	}
	if len(word) == 32 {
		return Printable(bytes.TrimRight(word, "\x00"))
	}
	return ""
}

// wordInt reads a 32-byte word as a small non-negative int; a word with any
// of its upper 28 bytes set is too large to index a return buffer.
func wordInt(word []byte) (int, bool) {
	for _, b := range word[:28] {
		if b != 0 {
			return 0, false
		}
	}
	return int(binary.BigEndian.Uint32(word[28:])), true
}

// Printable is the one rule for a token's name or symbol however the chain
// spells it: trimmed, non-empty, at most MaxStringBytes of valid UTF-8 with
// no control characters; anything else yields "".
func Printable(raw []byte) string {
	text := strings.TrimSpace(string(raw))
	if text == "" || len(text) > MaxStringBytes || !utf8.ValidString(text) ||
		strings.IndexFunc(text, unicode.IsControl) != -1 {
		return ""
	}
	return text
}
