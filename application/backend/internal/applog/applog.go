package applog

import (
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
	logger := slog.New(handler(os.Stdout, level))
	current.Store(logger)
	// pkg/ cannot import internal/, so it logs through the slog default.
	slog.SetDefault(logger)
}

func handler(out io.Writer, level slog.Level) slog.Handler {
	return slog.NewJSONHandler(out, &slog.HandlerOptions{Level: level, ReplaceAttr: escapeAttr})
}

// Merchant paths and node error text reach docker logs: slog's JSON writes C1 controls and bidi overrides raw.
func escapeAttr(_ []string, attr slog.Attr) slog.Attr {
	switch attr.Value.Kind() {
	case slog.KindString:
		attr.Value = slog.StringValue(terminalsafe.Escape(cut(attr.Value.String())))
	case slog.KindAny:
		if err, ok := attr.Value.Any().(error); ok {
			attr.Value = slog.StringValue(terminalsafe.Escape(cut(err.Error())))
		}
	}
	return attr
}

// A node's oversized answer can reach an error whole; no value takes more than this from a log line.
const maxValueBytes = 8 << 10

func cut(text string) string {
	if len(text) <= maxValueBytes {
		return text
	}
	end := maxValueBytes
	for back := 0; back < utf8.UTFMax-1 && !utf8.RuneStart(text[end]); back++ {
		end--
	}
	return text[:end] + "… (truncated)"
}

func L() *slog.Logger {
	if l := current.Load(); l != nil {
		return l
	}
	return slog.Default()
}
