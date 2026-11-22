package applog

import (
	"io"
	"log/slog"
	"os"
	"sync/atomic"

	"fiatless/internal/terminalsafe"
)

var current atomic.Pointer[slog.Logger]

func Init(dev bool, level slog.Level) {
	out := io.Writer(os.Stdout)
	if dev {
		out = os.Stderr
	}
	logger := slog.New(handler(out, dev, level))
	current.Store(logger)
	// pkg/ cannot import internal/, so it logs through the slog default.
	slog.SetDefault(logger)
}

func handler(out io.Writer, text bool, level slog.Level) slog.Handler {
	opts := &slog.HandlerOptions{Level: level, ReplaceAttr: escapeAttr}
	if text {
		return slog.NewTextHandler(out, opts)
	}
	return slog.NewJSONHandler(out, opts)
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
