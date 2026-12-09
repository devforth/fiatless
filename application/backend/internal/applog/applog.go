package applog

import (
	"io"
	"log/slog"
	"os"
	"sync/atomic"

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
		attr.Value = slog.StringValue(terminalsafe.Escape(attr.Value.String()))
	case slog.KindAny:
		if err, ok := attr.Value.Any().(error); ok {
			attr.Value = slog.StringValue(terminalsafe.Escape(err.Error()))
		}
	}
	return attr
}

func L() *slog.Logger {
	if l := current.Load(); l != nil {
		return l
	}
	return slog.Default()
}
