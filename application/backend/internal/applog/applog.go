package applog

import (
	"bytes"
	"io"
	"log/slog"
	"os"
	"sync/atomic"
	"unicode/utf8"

	"github.com/devforth/fiatless/application/backend/internal/terminalsafe"
)

var current atomic.Pointer[slog.Logger]

// JSON lines on stdout on every network, the form log collection reads.
func Init(level slog.Level) {
	logger := slog.New(handler(lineCap{os.Stdout}, level))
	current.Store(logger)
	// main's log calls and any dependency logging through log or slog's default get the same lines and cuts.
	slog.SetDefault(logger)
}

func handler(out io.Writer, level slog.Level) slog.Handler {
	return slog.NewJSONHandler(out, &slog.HandlerOptions{Level: level, ReplaceAttr: escapeAttr})
}

// Docker's log copier splits a longer line, its newline counted, into partial entries many collectors never join.
const maxLineBytes = 16 << 10

// slog writes each record with one Write, so a line past the cap is replaced whole; nothing is kept between calls.
type lineCap struct{ out io.Writer }

func (c lineCap) Write(line []byte) (int, error) {
	if len(line) <= maxLineBytes {
		return c.out.Write(line)
	}
	// The head keeps the original's time, level and msg, which slog writes first; its value is cut like any other.
	var cut bytes.Buffer
	slog.New(handler(&cut, slog.LevelError)).Error("log line cut",
		"bytes", len(line), "head", string(line[:maxValueBytes+1]))
	if _, err := c.out.Write(cut.Bytes()); err != nil {
		return 0, err
	}
	return len(line), nil
}

// Merchant paths and node error text reach docker logs: slog's JSON writes C1 controls and bidi overrides raw.
func escapeAttr(_ []string, attr slog.Attr) slog.Attr {
	switch attr.Value.Kind() {
	case slog.KindString:
		attr.Value = slog.StringValue(escape(attr.Value.String()))
	case slog.KindAny:
		if err, ok := attr.Value.Any().(error); ok {
			attr.Value = slog.StringValue(escape(err.Error()))
		}
	}
	return attr
}

// A node's oversized answer can reach an error whole; no value takes more than this from a log line.
const maxValueBytes = 8 << 10

// Cut before escaping, which bounds the work, and again by the bytes the line takes once escaped and quoted.
func escape(text string) string {
	safe, written := terminalsafe.Escape(cut(text)), 0
	for index, r := range safe {
		if written += jsonBytes(r); written > maxValueBytes {
			return safe[:index] + "… (truncated)"
		}
	}
	if len(text) > maxValueBytes {
		return safe + "… (truncated)"
	}
	return safe
}

func cut(text string) string {
	if len(text) <= maxValueBytes {
		return text
	}
	end := maxValueBytes
	for back := 0; back < utf8.UTFMax-1 && !utf8.RuneStart(text[end]); back++ {
		end--
	}
	return text[:end]
}

// slog's JSON quotes these and spells the line separators out; terminalsafe passed no other control.
func jsonBytes(r rune) int {
	switch r {
	case '"', '\\', '\n', '\t':
		return 2
	case '\u2028', '\u2029':
		return 6
	}
	return utf8.RuneLen(r)
}

func L() *slog.Logger {
	if l := current.Load(); l != nil {
		return l
	}
	return slog.Default()
}
