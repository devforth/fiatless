package tokenmeta

import (
	"bytes"
	"encoding/binary"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ERC-20 getter selectors; a TRC-20 answers the same ones.
const (
	SelectorDecimals = "313ce567"
	SelectorSymbol   = "95d89b41"
	SelectorName     = "06fdde03"
)

const MaxStringBytes = 100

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

// Dynamic ABI string first, then bytes32 for tokens that predate the standard.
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

func wordInt(word []byte) (int, bool) {
	for _, b := range word[:28] {
		if b != 0 {
			return 0, false
		}
	}
	return int(binary.BigEndian.Uint32(word[28:])), true
}

func Printable(raw []byte) string {
	text := strings.TrimSpace(string(raw))
	if text == "" || len(text) > MaxStringBytes || !utf8.ValidString(text) ||
		strings.IndexFunc(text, unicode.IsControl) != -1 {
		return ""
	}
	return text
}
