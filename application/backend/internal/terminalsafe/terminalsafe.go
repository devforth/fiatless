// Package terminalsafe escapes text from nodes and merchants before a terminal shows it: the CLI's output and the logs.
package terminalsafe

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Escapes control and bidirectional formatting characters but newline and tab, and bytes that are not UTF-8.
func Escape(text string) string {
	if utf8.ValidString(text) && !strings.ContainsFunc(text, drives) {
		return text
	}
	var safe strings.Builder
	for index := 0; index < len(text); {
		r, size := utf8.DecodeRuneInString(text[index:])
		switch {
		case r == utf8.RuneError && size == 1:
			fmt.Fprintf(&safe, `\x%02x`, text[index])
		case drives(r):
			safe.WriteString(strings.Trim(strconv.QuoteRune(r), "'"))
		default:
			safe.WriteString(text[index : index+size])
		}
		index += size
	}
	return safe.String()
}

func drives(r rune) bool {
	return r != '\n' && r != '\t' && (unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r))
}
